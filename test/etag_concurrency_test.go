package odata_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	odata "github.com/nlstn/go-odata"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type ConcurrentETagItem struct {
	ID       int    `json:"Id" odata:"key"`
	Name     string `json:"Name"`
	Revision int    `json:"Revision" odata:"etag"`
}

type etagWriteBarrierKey struct{}

type etagWriteBarrier struct {
	ready   chan struct{}
	proceed chan struct{}
}

func (ConcurrentETagItem) ODataBeforeUpdate(ctx context.Context, _ *http.Request) error {
	return waitForConcurrentETagWriter(ctx)
}

func (ConcurrentETagItem) ODataBeforeDelete(ctx context.Context, _ *http.Request) error {
	return waitForConcurrentETagWriter(ctx)
}

func waitForConcurrentETagWriter(ctx context.Context) error {
	barrier, ok := ctx.Value(etagWriteBarrierKey{}).(etagWriteBarrier)
	if !ok {
		return nil
	}
	barrier.ready <- struct{}{}
	select {
	case <-barrier.proceed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestPostgresConcurrentConditionalWrites(t *testing.T) {
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_DSN is required")
	}
	db, err := gorm.Open(postgres.Open(dsn))
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if err := db.AutoMigrate(&ConcurrentETagItem{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Migrator().DropTable(&ConcurrentETagItem{}) })

	svc, err := odata.NewService(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterEntity(&ConcurrentETagItem{}); err != nil {
		t.Fatal(err)
	}

	for i, method := range []string{http.MethodPatch, http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			id := i + 1
			if err := db.Create(&ConcurrentETagItem{ID: id, Name: "initial", Revision: 1}).Error; err != nil {
				t.Fatal(err)
			}
			path := fmt.Sprintf("/ConcurrentETagItems(%d)", id)
			first := httptest.NewRecorder()
			svc.ServeHTTP(first, httptest.NewRequest(http.MethodGet, path, nil))
			tag := first.Header().Get("ETag")
			if first.Code != http.StatusOK || tag == "" {
				t.Fatalf("GET returned %d, ETag %q: %s", first.Code, tag, first.Body)
			}

			barrier := etagWriteBarrier{ready: make(chan struct{}, 2), proceed: make(chan struct{})}
			ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), etagWriteBarrierKey{}, barrier), 5*time.Second)
			defer cancel()
			replies := make(chan *httptest.ResponseRecorder, 2)
			for _, name := range []string{"first", "second"} {
				go func() {
					var body string
					if method != http.MethodDelete {
						body = fmt.Sprintf(`{"Name":%q}`, name)
					}
					req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("If-Match", tag)
					res := httptest.NewRecorder()
					svc.ServeHTTP(res, req)
					replies <- res
				}()
			}
			for range 2 {
				select {
				case <-barrier.ready:
				case <-ctx.Done():
					t.Fatal("both writers must reach the hook before either can write")
				}
			}
			close(barrier.proceed)

			firstWrite, secondWrite := <-replies, <-replies
			if firstWrite.Code == http.StatusPreconditionFailed {
				firstWrite, secondWrite = secondWrite, firstWrite
			}
			if firstWrite.Code != http.StatusNoContent || secondWrite.Code != http.StatusPreconditionFailed {
				t.Fatalf("want 204 and 412, got %d (%s) and %d (%s)", firstWrite.Code, firstWrite.Body, secondWrite.Code, secondWrite.Body)
			}
		})
	}
}
