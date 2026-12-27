package async

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nlstn/go-odata/internal/auth"
	"github.com/nlstn/go-odata/internal/version"
	"gorm.io/gorm"
)

const (
	// DefaultJobRetention is the default amount of time completed jobs are retained.
	DefaultJobRetention = 24 * time.Hour
)

var defaultJobRetention = DefaultJobRetention

// JobStatus represents the lifecycle state of an asynchronous job.
type JobStatus string

const (
	// JobPending indicates the job has been created but not yet completed.
	JobPending JobStatus = "pending"
	// JobRunning indicates the job handler is executing.
	JobRunning JobStatus = "running"
	// JobCompleted indicates the job handler succeeded and produced a response.
	JobCompleted JobStatus = "completed"
	// JobFailed indicates the job handler finished with an error.
	JobFailed JobStatus = "failed"
	// JobCanceled indicates the job was canceled before completion.
	JobCanceled JobStatus = "canceled"
)

// StoredResponse captures the output of an asynchronous job for later replay.
type StoredResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// Job represents the execution of an asynchronous handler.
type Job struct {
	ID          string
	Status      JobStatus
	CreatedAt   time.Time
	UpdatedAt   time.Time
	CompletedAt *time.Time
	Response    *StoredResponse
	Error       string

	monitorURL string
	ownerScope string
	retryAfter *time.Duration

	cancel  context.CancelFunc
	done    chan struct{}
	manager *Manager
}

// WithMonitorURL sets the URL clients should poll for job status.
func WithMonitorURL(url string) JobOption {
	return func(j *Job) {
		j.monitorURL = url
	}
}

// WithOwnerScope gives a persisted monitor its authenticated caller binding.
func WithOwnerScope(scope string) JobOption {
	return func(j *Job) { j.ownerScope = scope }
}

// WithRetryAfter configures an optional Retry-After header for the job.
func WithRetryAfter(d time.Duration) JobOption {
	return func(j *Job) {
		j.retryAfter = &d
	}
}

// JobOption mutates a job at creation time.
type JobOption func(*Job)

// Handler is the unit of work executed for an asynchronous job.
type Handler func(ctx context.Context) (*StoredResponse, error)

// Manager supervises asynchronous jobs, tracking their lifecycle and cleanup.
type Manager struct {
	mu            sync.Mutex
	jobs          map[string]*Job
	ttl           time.Duration
	cleanupTicker *time.Ticker
	stopCleanup   chan struct{}
	db            *gorm.DB
}

type managerConfig struct {
	disableRetention bool
}

// ManagerOption configures behaviour of NewManager.
type ManagerOption func(*managerConfig)

// WithRetentionDisabled prevents the manager from applying a default TTL and disables cleanup.
func WithRetentionDisabled() ManagerOption {
	return func(cfg *managerConfig) {
		cfg.disableRetention = true
	}
}

// NewManager constructs a Manager with the supplied TTL for completed jobs.
// A zero TTL applies DefaultJobRetention unless WithRetentionDisabled is provided.
func NewManager(db *gorm.DB, ttl time.Duration, opts ...ManagerOption) (*Manager, error) {
	if db == nil {
		return nil, errors.New("async: database handle is required")
	}

	if err := db.AutoMigrate(&JobRecord{}); err != nil {
		return nil, err
	}

	cfg := managerConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	effectiveTTL := ttl
	if cfg.disableRetention {
		effectiveTTL = 0
	} else if effectiveTTL <= 0 {
		effectiveTTL = defaultJobRetention
	}

	m := &Manager{
		jobs:        make(map[string]*Job),
		ttl:         effectiveTTL,
		stopCleanup: make(chan struct{}),
		db:          db,
	}

	if effectiveTTL > 0 {
		interval := effectiveTTL / 2
		if interval <= 0 {
			interval = effectiveTTL
		}
		m.cleanupTicker = time.NewTicker(interval)
		go func() {
			for {
				select {
				case <-m.cleanupTicker.C:
					m.cleanupExpired()
				case <-m.stopCleanup:
					m.cleanupTicker.Stop()
					return
				}
			}
		}()
	}

	return m, nil
}

// Close stops the manager's background cleanup.
func (m *Manager) Close() {
	if m.cleanupTicker == nil {
		return
	}
	select {
	case <-m.stopCleanup:
		// already closed
	default:
		close(m.stopCleanup)
	}
}

// StartJob registers a new asynchronous job and launches the handler in a goroutine.
func (m *Manager) StartJob(ctx context.Context, handler Handler, opts ...JobOption) (*Job, error) {
	if handler == nil {
		return nil, errors.New("async: handler is required")
	}

	id, err := generateID()
	if err != nil {
		return nil, err
	}

	now := time.Now()
	job := &Job{
		ID:        id,
		Status:    JobPending,
		CreatedAt: now,
		UpdatedAt: now,
		done:      make(chan struct{}),
		manager:   m,
	}

	for _, opt := range opts {
		opt(job)
	}

	jobCtx, cancel := context.WithCancel(ctx)
	job.cancel = cancel

	record := &JobRecord{
		ID:                job.ID,
		OwnerScope:        job.ownerScope,
		Status:            job.Status,
		CreatedAt:         job.CreatedAt,
		UpdatedAt:         job.UpdatedAt,
		MonitorURL:        job.monitorURL,
		RetryAfterSeconds: durationToSeconds(job.retryAfter),
	}

	if err := m.db.Create(record).Error; err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.jobs[job.ID] = job
	m.mu.Unlock()

	go m.run(job, jobCtx, handler)

	return job, nil
}

// GetJob retrieves an active job by ID.
func (m *Manager) GetJob(id string) (*Job, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job, ok := m.jobs[id]
	return job, ok
}

// WaitForActiveJobs blocks until every job active at the time of the call has
// reached a terminal state. Callers must prevent new jobs from being submitted
// when they require the manager to remain idle after this method returns.
func (m *Manager) WaitForActiveJobs() {
	m.mu.Lock()
	jobs := make([]*Job, 0, len(m.jobs))
	for _, job := range m.jobs {
		jobs = append(jobs, job)
	}
	m.mu.Unlock()

	for _, job := range jobs {
		job.Wait()
	}
}

// CancelJob requests cancellation of the specified job.
func (m *Manager) CancelJob(id string) bool {
	m.mu.Lock()
	job, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return false
	}

	if job.Status == JobCompleted || job.Status == JobFailed || job.Status == JobCanceled {
		m.mu.Unlock()
		return false
	}

	cancel := job.cancel
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	return true
}

// Wait blocks until the job reaches a terminal state.
func (j *Job) Wait() {
	<-j.done
}

func (m *Manager) run(job *Job, ctx context.Context, handler Handler) {
	defer close(job.done)

	m.updateStatus(job, JobRunning)

	resp, err := handler(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled) {
			m.finish(job, JobCanceled, resp, nil)
			return
		}
		m.finish(job, JobFailed, resp, err)
		return
	}

	m.finish(job, JobCompleted, resp, nil)
}

func (m *Manager) updateStatus(job *Job, status JobStatus) {
	now := time.Now()

	m.mu.Lock()
	job.Status = status
	job.UpdatedAt = now
	m.mu.Unlock()

	if err := m.db.Model(&JobRecord{}).
		Where("id = ?", job.ID).
		Updates(map[string]interface{}{
			"status":     status,
			"updated_at": now,
		}).Error; err != nil {
		log.Printf("async: failed to persist status for job %s: %v", job.ID, err)
	}
}

func (m *Manager) finish(job *Job, status JobStatus, resp *StoredResponse, err error) {
	now := time.Now()
	cloned := cloneStoredResponse(resp)
	var errText string
	if err != nil {
		errText = err.Error()
	}

	statusValue, headers, body, serErr := storedResponseToRecord(cloned)
	if serErr != nil {
		log.Printf("async: failed to serialize response for job %s: %v", job.ID, serErr)
		statusValue, headers, body = nil, nil, nil
	}

	m.mu.Lock()
	job.Status = status
	job.UpdatedAt = now
	job.CompletedAt = &now
	job.Response = cloned
	job.Error = errText
	delete(m.jobs, job.ID)
	m.mu.Unlock()

	updates := map[string]interface{}{
		"status":           status,
		"updated_at":       now,
		"completed_at":     &now,
		"error_text":       errText,
		"response_headers": headers,
		"response_body":    body,
	}
	if statusValue != nil {
		updates["response_status"] = *statusValue
	} else {
		updates["response_status"] = nil
	}

	if err := m.db.Model(&JobRecord{}).
		Where("id = ?", job.ID).
		Updates(updates).Error; err != nil {
		log.Printf("async: failed to persist completion for job %s: %v", job.ID, err)
	}
}

func cloneStoredResponse(resp *StoredResponse) *StoredResponse {
	if resp == nil {
		return nil
	}
	cloned := &StoredResponse{
		StatusCode: resp.StatusCode,
		Body:       append([]byte(nil), resp.Body...),
	}
	if resp.Header != nil {
		cloned.Header = make(http.Header, len(resp.Header))
		for k, vv := range resp.Header {
			cloned.Header[k] = append([]string(nil), vv...)
		}
	} else {
		cloned.Header = make(http.Header)
	}
	return cloned
}

func generateID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (m *Manager) cleanupExpired() {
	if m.ttl <= 0 {
		return
	}

	cutoff := time.Now().Add(-m.ttl)

	if err := m.db.Where("completed_at IS NOT NULL AND completed_at < ?", cutoff).
		Delete(&JobRecord{}).Error; err != nil {
		log.Printf("async: failed to delete expired jobs: %v", err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	for id, job := range m.jobs {
		if job.CompletedAt == nil {
			continue
		}
		if job.CompletedAt.Before(cutoff) {
			delete(m.jobs, id)
		}
	}
}

// WriteInitialResponse writes the HTTP 202 response acknowledging an async job.
func WriteInitialResponse(w http.ResponseWriter, job *Job) {
	w.Header().Set("Cache-Control", "no-store")
	if job == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	location := job.monitorURL
	if location == "" {
		location = job.ID
	}
	w.Header().Set("Location", location)
	w.Header().Set("Preference-Applied", "respond-async")
	if job.retryAfter != nil {
		w.Header().Set("Retry-After", formatRetryAfter(*job.retryAfter))
	}
	w.WriteHeader(http.StatusAccepted)
}

func formatRetryAfter(d time.Duration) string {
	if d <= 0 {
		return "0"
	}
	seconds := int64(math.Ceil(d.Seconds()))
	return strconv.FormatInt(seconds, 10)
}

// jobSnapshot holds a read-only view of a job's state.
type jobSnapshot struct {
	status     JobStatus
	retryAfter *time.Duration
	response   *StoredResponse
	err        string
	monitorURL string
}

// ServeMonitor handles HTTP requests for job status monitoring.
func (m *Manager) ServeMonitor(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	scope, required := auth.AsyncJobOwnership(r.Context())
	if required && scope == "" {
		http.NotFound(w, r)
		return
	}

	id := extractJobID(r)
	if id == "" {
		http.NotFound(w, r)
		return
	}

	// Sanitize the job ID before using it in log entries to prevent log forgery.
	safeID := strings.ReplaceAll(id, "\n", "")
	safeID = strings.ReplaceAll(safeID, "\r", "")

	var record JobRecord
	db := m.db
	if r != nil {
		db = db.WithContext(r.Context())
	}

	if err := db.First(&record, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			http.NotFound(w, r)
			return
		}
		log.Printf("async: failed to load job %s: %v", safeID, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	if record.OwnerScope != scope {
		http.NotFound(w, r)
		return
	}

	snapshot, err := recordToSnapshot(&record)
	if err != nil {
		log.Printf("async: failed to deserialize job %s: %v", safeID, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	switch r.Method {
	case http.MethodDelete:
		if m.CancelJob(id) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if snapshot.status == JobCanceled {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if snapshot.status == JobCompleted || snapshot.status == JobFailed {
			m.mu.Lock()
			delete(m.jobs, id)
			m.mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet, http.MethodHead, "":
		// continue
	default:
		w.Header().Set("Allow", "GET, HEAD, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	switch snapshot.status {
	case JobPending, JobRunning:
		location := snapshot.monitorURL
		if location == "" {
			location = id
		}
		w.Header().Set("Location", location)
		w.Header().Set("Preference-Applied", "respond-async")
		if snapshot.retryAfter != nil {
			w.Header().Set("Retry-After", formatRetryAfter(*snapshot.retryAfter))
		}
		w.WriteHeader(http.StatusAccepted)
	case JobCompleted:
		writeStoredResponse(w, r, snapshot.response)
	case JobFailed:
		if snapshot.response != nil {
			writeStoredResponse(w, r, snapshot.response)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		if snapshot.err != "" && r.Method != http.MethodHead {
			writeBytes(w, []byte(snapshot.err))
		}
	case JobCanceled:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}

// A completed monitor response is 200; the original operation's status is
// carried in AsyncResult or the embedded HTTP response (OData Protocol 11.6).
func writeStoredResponse(w http.ResponseWriter, r *http.Request, resp *StoredResponse) {
	if resp == nil {
		resp = &StoredResponse{StatusCode: http.StatusOK}
	}
	status := resp.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	monitorVersion := version.GetVersion(r.Context()).String()
	// A direct Manager caller may not have passed through the router.
	if max := r.Header.Get("OData-MaxVersion"); max != "" {
		monitorVersion = version.NegotiateVersion(max).String()
	}
	accept := strings.TrimSpace(r.Header.Get("Accept"))
	embedded := monitorVersion == "4.0" && accept == ""
	for _, part := range strings.Split(accept, ",") {
		mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil || mediaType != "application/http" {
			continue
		}
		if q, exists := params["q"]; exists {
			if quality, err := strconv.ParseFloat(q, 64); err != nil || quality <= 0 {
				continue
			}
		}
		embedded = true
		break
	}

	if embedded {
		// Serialize the stored response, not the status monitor's headers.
		// The body is already materialized, so use an exact Content-Length.
		headers := resp.Header.Clone()
		headers.Del("Content-Length")
		headers.Del("Transfer-Encoding")
		inner := &http.Response{
			StatusCode:    status,
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        headers,
			Body:          io.NopCloser(bytes.NewReader(resp.Body)),
			ContentLength: int64(len(resp.Body)),
		}
		var payload bytes.Buffer
		if err := inner.Write(&payload); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/http")
		w.Header().Set("Content-Length", strconv.Itoa(payload.Len()))
		if monitorVersion != "4.0" {
			w.Header().Set("AsyncResult", strconv.Itoa(status))
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			writeBytes(w, payload.Bytes())
		}
		return
	}

	copyHeader(w.Header(), resp.Header)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("AsyncResult", strconv.Itoa(status))
	// The completed HTTP operation is represented by the result headers
	// and body. The outer response negotiates its own OData version.
	for key := range w.Header() {
		if strings.EqualFold(key, "OData-Version") {
			delete(w.Header(), key)
		}
	}
	w.Header()["OData-Version"] = []string{monitorVersion}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead && len(resp.Body) > 0 {
		writeBytes(w, resp.Body)
	}
}

func copyHeader(dst, src http.Header) {
	for k := range dst {
		dst.Del(k)
	}
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func writeBytes(w http.ResponseWriter, body []byte) {
	if len(body) == 0 {
		return
	}
	if _, err := w.Write(body); err != nil {
		return
	}
}

func extractJobID(r *http.Request) string {
	if r == nil || r.URL == nil {
		return ""
	}
	p := r.URL.Path
	if p == "" || p == "/" {
		return ""
	}
	p = strings.TrimSuffix(p, "/")
	return path.Base(p)
}

// MonitorURL returns the URL clients should poll for this job.
func (j *Job) MonitorURL() string {
	return j.monitorURL
}

// RetryAfter returns the configured retry duration if present.
func (j *Job) RetryAfter() (time.Duration, bool) {
	if j.retryAfter == nil {
		return 0, false
	}
	return *j.retryAfter, true
}

// SetRetryAfter updates the retry-after duration for the job. A non-positive
// duration clears the setting.
func (j *Job) SetRetryAfter(d time.Duration) error {
	if j == nil {
		return nil
	}

	var seconds *int
	if j.manager != nil {
		j.manager.mu.Lock()
	}
	if d <= 0 {
		j.retryAfter = nil
	} else {
		dCopy := d
		j.retryAfter = &dCopy
	}
	seconds = durationToSeconds(j.retryAfter)
	if j.manager != nil {
		j.manager.mu.Unlock()
	}

	if j.manager == nil || j.manager.db == nil {
		return nil
	}

	return j.manager.db.Model(&JobRecord{}).
		Where("id = ?", j.ID).
		Update("retry_after_seconds", seconds).Error
}

// SetMonitorURL updates the monitoring URL for the job.
func (j *Job) SetMonitorURL(url string) error {
	if j == nil {
		return nil
	}

	if j.manager != nil {
		j.manager.mu.Lock()
	}
	j.monitorURL = url
	if j.manager != nil {
		j.manager.mu.Unlock()
	}

	if j.manager == nil || j.manager.db == nil {
		return nil
	}

	return j.manager.db.Model(&JobRecord{}).
		Where("id = ?", j.ID).
		Update("monitor_url", url).Error
}

func durationToSeconds(d *time.Duration) *int {
	if d == nil {
		return nil
	}
	seconds := int(math.Ceil(d.Seconds()))
	if seconds <= 0 {
		zero := 0
		return &zero
	}
	return &seconds
}

func secondsToDuration(seconds *int) *time.Duration {
	if seconds == nil {
		return nil
	}
	d := time.Duration(*seconds) * time.Second
	return &d
}

func recordToSnapshot(record *JobRecord) (jobSnapshot, error) {
	retry := secondsToDuration(record.RetryAfterSeconds)
	resp, err := storedResponseFromRecord(record.ResponseStatus, record.ResponseHeaders, record.ResponseBody)
	if err != nil {
		return jobSnapshot{}, err
	}
	snapshot := jobSnapshot{
		status:     record.Status,
		response:   resp,
		err:        record.ErrorText,
		monitorURL: record.MonitorURL,
	}
	if retry != nil {
		snapshot.retryAfter = retry
	}
	return snapshot, nil
}

// ErrorMessage returns the stored error for the job.
func (j *Job) ErrorMessage() string {
	return j.Error
}

// IsTerminal reports whether the job has completed execution.
func (j *Job) IsTerminal() bool {
	switch j.Status {
	case JobCompleted, JobFailed, JobCanceled:
		return true
	default:
		return false
	}
}
