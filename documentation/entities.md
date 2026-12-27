# Entity Definition

This guide covers how to define entities in go-odata using Go structs with appropriate tags.

## Table of Contents

- [Basic Entity](#basic-entity)
- [Custom Entity Set Names](#custom-entity-set-names)
- [Entity with Rich Metadata](#entity-with-rich-metadata)
- [Entity with Relationships](#entity-with-relationships)
- [Composite Keys](#composite-keys)
- [Server-generated Keys](#server-generated-keys)
- [Working with UUID/GUID Keys](#working-with-uuidguid-keys)
- [Supported Tags](#supported-tags)
- [Computed and Excluded Fields](#computed-and-excluded-fields)
- [Read Hooks and Query Options](#read-hooks-and-query-options)
- [Navigation-Only Entities](#navigation-only-entities)
- [Entity Type Inheritance](#entity-type-inheritance)
- [Abstract Entity Types](#abstract-entity-types)

## Basic Entity

Define your entities using Go structs with appropriate tags:

```go
type Product struct {
    ID          uint    `json:"ID" gorm:"primaryKey" odata:"key"`
    Name        string  `json:"Name" gorm:"not null" odata:"required"`
    Description string  `json:"Description"`
    Price       float64 `json:"Price" gorm:"not null"`
    Category    string  `json:"Category" gorm:"not null"`
}
```

**Register the entity:**

```go
service, err := odata.NewService(db)
if err != nil {
    log.Fatal(err)
}
if err := service.RegisterEntity(&Product{}); err != nil {
    // Surface registration errors like invalid tags or duplicate entity set names.
    return err
}
```

Always bubble up registration errors—problems such as malformed tags or duplicate entity names are detected during
`RegisterEntity` and should be fixed before serving requests.

## Custom Entity Set Names

By default, go-odata automatically pluralizes entity names to create entity set names. For example, a `Product` entity becomes a `Products` entity set accessible at `/Products`. However, some words don't pluralize correctly (like "News", "Series", "Species") or you may want to use a custom name.

You can override the automatic pluralization by implementing an `EntitySetName()` method on your entity type:

```go
type News struct {
    ID      int    `json:"id" odata:"key"`
    Title   string `json:"title" odata:"required"`
    Content string `json:"content"`
}

// EntitySetName returns the custom entity set name
func (News) EntitySetName() string {
    return "News"
}
```

**Register the entity:**

```go
service, err := odata.NewService(db)
if err != nil {
    log.Fatal(err)
}
if err := service.RegisterEntity(&News{}); err != nil {
    return err
}
// The entity set will be accessible at /News instead of /Newses
```

**Additional examples:**

```go
type Species struct {
    ID   int    `json:"id" odata:"key"`
    Name string `json:"name"`
}

func (Species) EntitySetName() string {
    return "Species"  // Instead of "Specieses"
}

type Headquarters struct {
    ID      int    `json:"id" odata:"key"`
    Address string `json:"address"`
}

func (Headquarters) EntitySetName() string {
    return "Headquarters"  // Instead of "Headquarterses"
}
```

The `EntitySetName()` method works with both value and pointer receivers, similar to how GORM's `TableName()` method works. This gives you full control over how your entities are exposed in the OData API.

**Common use cases:**

- Already-plural words: News, Series, Species, Data, Information
- Mass nouns that don't pluralize: Equipment, Furniture, Luggage
- Proper nouns ending in 's': Windows, Linus
- Custom API design: You might want "People" instead of "Persons" or "Staff" instead of "Employees"

## Entity with Rich Metadata

Add metadata facets to provide richer type information in the OData metadata document:

```go
type Product struct {
    ID          int       `json:"id" gorm:"primaryKey" odata:"key"`
    Name        string    `json:"name" odata:"required,maxlength=100"`
    Description string    `json:"description" odata:"maxlength=1000,nullable"`
    SKU         string    `json:"sku" odata:"maxlength=50,default=AUTO"`
    Price       float64   `json:"price" odata:"precision=10,scale=2"`
    Stock       int       `json:"stock" odata:"default=0"`
    Active      bool      `json:"active" odata:"default=true"`
    CreatedAt   time.Time `json:"createdAt"`
}
```

These metadata facets will be reflected in the generated `$metadata` document, helping clients understand the data model constraints.

## Entity with Relationships

Define relationships between entities using GORM foreign key tags:

```go
type Order struct {
    ID          int       `json:"id" gorm:"primaryKey" odata:"key"`
    OrderNumber string    `json:"orderNumber" odata:"required,maxlength=50"`
    CustomerID  int       `json:"customerId" odata:"required"`
    Customer    *Customer `json:"customer" gorm:"foreignKey:CustomerID;references:ID"`
    TotalAmount float64   `json:"totalAmount" odata:"precision=10,scale=2"`
    OrderDate   time.Time `json:"orderDate"`
    Items       []OrderItem `json:"items" gorm:"foreignKey:OrderID;references:ID"`
}

type Customer struct {
    ID     int     `json:"id" gorm:"primaryKey" odata:"key"`
    Name   string  `json:"name" odata:"required,maxlength=100"`
    Email  string  `json:"email" odata:"maxlength=255"`
    Orders []Order `json:"orders" gorm:"foreignKey:CustomerID;references:ID"`
}
```

**Accessing related entities:**

```bash
# Get customer with expanded orders
GET /Customers(1)?$expand=Orders

# Get order with customer details
GET /Orders(1)?$expand=Customer
```

## Composite Keys

For entities with composite keys, mark multiple fields with `odata:"key"`:

```go
type OrderItem struct {
    OrderID   int     `json:"orderId" gorm:"primaryKey" odata:"key"`
    ProductID int     `json:"productId" gorm:"primaryKey" odata:"key"`
    Quantity  int     `json:"quantity" odata:"required"`
    Price     float64 `json:"price" odata:"precision=10,scale=2"`
}
```

**Accessing entities with composite keys:**

```bash
GET /OrderItems(OrderID=1,ProductID=5)
```

## Server-generated Keys

Use the `generate` directive to have go-odata assign key values before persistence. This is helpful when your database does not provide auto-increment columns or when you want consistent identifiers across storage backends.

```go
type APIKey struct {
    KeyID string    `json:"KeyID" gorm:"type:char(36);primaryKey" odata:"key,generate=uuid"`
    Owner string    `json:"Owner" odata:"required"`
    Notes string    `json:"Notes"`
}
```

When a client posts a new `APIKey` without a `KeyID`, the service resolves the `uuid` generator and injects a freshly minted identifier before the record is saved. The same logic runs for each entity in a bulk request.

Register additional generators on the `Service` when you need different formats:

```go
service, err := odata.NewService(db)
if err != nil {
    log.Fatal(err)
}

service.RegisterKeyGenerator("snowflake", func(ctx context.Context) (interface{}, error) {
    return time.Now().UnixNano(), nil
})
```

> Requires `import "context"` and `import "time"`.

After registration you can reference `odata:"key,generate=snowflake"` on your entity fields. Generator names are validated during metadata analysis to catch typos early.

## Working with UUID/GUID Keys

When using UUIDs (Universally Unique Identifiers) or GUIDs as entity keys, the formatting requirements differ between key access paths and filter expressions. Understanding these differences is essential to avoid common issues.

### Key Access (Entity by ID)

When accessing an entity directly by its UUID key in the URL path, **do not use quotes** around the UUID value:

```bash
✅ Correct:
GET /Clubs(b5937c38-0b97-43ff-b7b3-61133b37d6fc)
GET /APIKeys(e7c9d5fe-19e2-4c88-8e3b-79de0cf4af01)

❌ Incorrect:
GET /Clubs('b5937c38-0b97-43ff-b7b3-61133b37d6fc')
```

The quoted version generates SQL with nested quotes (e.g., `WHERE id = "'uuid'"` instead of `WHERE id = 'uuid'`), causing the query to fail.

**Example entity definition:**

```go
type Club struct {
    ID   string `json:"id" gorm:"type:uuid;primaryKey" odata:"key"`
    Name string `json:"name" odata:"required"`
}
```

### Filter Expressions

In `$filter` query options, UUID values used as string literals **must be quoted**:

```bash
✅ Correct:
GET /Members?$filter=clubId eq 'b5937c38-0b97-43ff-b7b3-61133b37d6fc'
GET /APIKeys?$filter=Owner eq 'Integration Tests'

❌ Incorrect:
GET /Members?$filter=clubId eq b5937c38-0b97-43ff-b7b3-61133b37d6fc
```

Without quotes, the OData parser treats hyphens as operators, resulting in an error like "unexpected token after expression."

### OData v4 GUID Type

The OData v4 specification provides multiple ways to represent GUIDs, depending on how you define the field in Go:

**For `string` type UUIDs** (most common):
```go
ID string `json:"id" gorm:"type:uuid;primaryKey" odata:"key"`
```
- Exposed as `Edm.String` in OData metadata
- **Key access**: `/Entity(uuid-value)` (no quotes)
- **Filter**: `?$filter=field eq 'uuid-value'` (single quotes)

**For `uuid.UUID` type UUIDs**:
```go
import "github.com/google/uuid"
ID uuid.UUID `json:"id" gorm:"type:uuid;primaryKey" odata:"key"`
```
- Exposed as `Edm.Guid` in OData metadata
- **Key access**: `/Entity(uuid-value)` or `/Entity(guid'uuid-value')` (both work)
- **Filter**: `?$filter=field eq guid'uuid-value'` (typed GUID literal)

Most Go applications use `string` type with `gorm:"type:uuid"`, so you'll typically use string literal syntax (`'uuid-value'`) in filters, not the `guid'value'` syntax.

### Complete Example

```go
type Member struct {
    ID      string `json:"id" gorm:"type:uuid;primaryKey" odata:"key,generate=uuid"`
    ClubID  string `json:"clubId" gorm:"type:uuid;not null" odata:"required"`
    Name    string `json:"name" odata:"required"`
}

type Club struct {
    ID      string   `json:"id" gorm:"type:uuid;primaryKey" odata:"key,generate=uuid"`
    Name    string   `json:"name" odata:"required"`
    Members []Member `json:"members" gorm:"foreignKey:ClubID;references:ID"`
}
```

**Valid requests:**

```bash
# Get a specific club by ID (no quotes in path)
GET /Clubs(b5937c38-0b97-43ff-b7b3-61133b37d6fc)

# Filter members by club ID (quotes in filter expression)
GET /Members?$filter=clubId eq 'b5937c38-0b97-43ff-b7b3-61133b37d6fc'

# Combine multiple conditions
GET /Members?$filter=clubId eq 'b5937c38-0b97-43ff-b7b3-61133b37d6fc' and name eq 'John'

# Access related entities (no quotes in path)
GET /Clubs(b5937c38-0b97-43ff-b7b3-61133b37d6fc)/Members
```

### Quick Reference

| Context | Format | Example |
|---------|--------|---------|
| Entity by key | No quotes | `/Clubs(uuid-value)` |
| Composite key with UUID | No quotes | `/Items(OrderID=123,ItemID=uuid-value)` |
| Filter with string UUID | Single quotes | `?$filter=clubId eq 'uuid-value'` |
| Property comparison | Single quotes | `?$filter=id eq '...' and status eq 'active'` |

This distinction follows the OData v4 URL conventions where path segments containing key values are parsed differently than literal values within query expressions.

## Supported Tags

### OData Tags

| Tag | Description | Example |
|-----|-------------|---------|
| `-` | Excludes the field from OData entirely — not in metadata, not queryable, not in responses | `odata:"-"` |
| `key` | Marks the field as the entity key (required) | `odata:"key"` |
| `generate=NAME` | Uses a registered server-side key generator for the property | `odata:"key,generate=uuid"` |
| `etag` | Marks the field to be used for ETag generation | `odata:"etag"` |
| `required` | Marks the field as required | `odata:"required"` |
| `auto` | Marks the field as server-side automatic — clients cannot provide or modify it; adds `Core.Computed` annotation | `odata:"auto"` |
| `computed` | Marks the field as server-side computed with no database column — selectable via `$select` but not filterable, orderable, or writable by clients | `odata:"computed"` |
| `maxlength=N` | Sets the maximum length for string properties | `odata:"maxlength=100"` |
| `precision=N` | Sets the precision for numeric properties | `odata:"precision=10"` |
| `scale=N` | Sets the scale for decimal properties | `odata:"scale=2"` |
| `default=VALUE` | Sets the default value for the property | `odata:"default=AUTO"` |
| `nullable` | Explicitly marks the field as nullable | `odata:"nullable"` |
| `nullable=false` | Explicitly marks the field as non-nullable | `odata:"nullable=false"` |
| `searchable` | Marks field as searchable for `$search` queries | `odata:"searchable"` |
| `fuzziness=N` | Sets fuzzy matching tolerance for search. `fuzziness=1` (default) means exact substring match; `fuzziness=2` allows 1 character difference; `fuzziness=N` allows N-1 differences. Higher values are more permissive. | `odata:"searchable,fuzziness=2"` |
| `similarity=X` | Sets similarity score threshold for search (0.0-1.0, where 0.95=95% similar) | `odata:"searchable,similarity=0.8"` |
| `enum=NAME` | Marks the field as an enum type and associates it with the named enum type | `odata:"enum=ProductStatus"` |
| `flags` | Marks the enum property as a flags enum (supports bitwise combinations) | `odata:"enum=Permissions,flags"` |
| `contenttype=TYPE` | Sets the MIME content type for binary (`[]byte`) properties | `odata:"contenttype=image/png"` |
| `stream` | Marks the field as an OData named stream property (`Edm.Stream`) | `odata:"stream"` |
| `untyped` | Marks the field as `Edm.Untyped` — the property can hold arbitrary JSON values | `odata:"untyped"` |
| `annotation:TERM` | Adds an OData vocabulary annotation to the property | `odata:"annotation:Core.Immutable"` |

### JSON Tags

Use `json` tags to specify field names in JSON responses:

```go
type Product struct {
    ID   int    `json:"id" odata:"key"`
    Name string `json:"name" odata:"required"`
}
```

### GORM Tags

Use standard GORM tags for database configuration:

```go
type Product struct {
    ID          int       `gorm:"primaryKey"`
    Name        string    `gorm:"not null;index"`
    Description string    `gorm:"type:text"`
    CreatedAt   time.Time `gorm:"autoCreateTime"`
    UpdatedAt   time.Time `gorm:"autoUpdateTime"`
}
```

For relationships:

```go
type Order struct {
    CustomerID int       `gorm:"not null;index"`
    Customer   *Customer `gorm:"foreignKey:CustomerID;references:ID"`
}
```

## Type Mappings

Go types are automatically mapped to EDM types in the OData metadata:

| Go Type | EDM Type |
|---------|----------|
| `string` | `Edm.String` |
| `int`, `int32` | `Edm.Int32` |
| `int64` | `Edm.Int64` |
| `int16` | `Edm.Int16` |
| `int8` | `Edm.SByte` |
| `uint`, `uint32` | `Edm.Int64` |
| `uint64` | `Edm.Int64` |
| `uint16` | `Edm.Int32` |
| `uint8`, `byte` | `Edm.Byte` |
| `float32` | `Edm.Single` |
| `float64` | `Edm.Double` |
| `bool` | `Edm.Boolean` |
| `time.Time` | `Edm.DateTimeOffset` |
| `[]byte` | `Edm.Binary` |
| `json.RawMessage` | `Edm.Untyped` |
| `interface{}` / `any` | `Edm.Untyped` |

Properties tagged with `odata:"untyped"` are always reported as `Edm.Untyped` in the metadata document regardless of their Go type.

A named `[]string` type with a `database/sql.Scanner` and `driver.Valuer` is exposed as
`Collection(Edm.String)` when it uses Go's default JSON encoding. Its GORM type hints still
control storage (for example, PostgreSQL `text[]`); they do not control the OData metadata.
A nil slice, including one scanned from SQL NULL, is returned as `[]`. The items are
non-nullable strings; this mapping does not cover nullable elements or custom JSON/text
marshalers.

## Computed and Excluded Fields

Use special `odata` tags to handle struct fields that have no corresponding database column, or that you want to hide from the OData API entirely.

### `odata:"-"` — Exclude a field from OData

A field tagged `odata:"-"` is stripped from `metadata.Properties` at registration time. It will **not**:
- Appear in the `$metadata` document
- Be serialised in JSON responses
- Be accepted in `$select`, `$filter`, or `$orderby`

This is useful for private/internal fields that should never be exposed via the API.

```go
type Employee struct {
    ID             int    `json:"id"              gorm:"primaryKey"      odata:"key"`
    Name           string `json:"name"            odata:"required"`
    InternalSecret string `json:"-" gorm:"-"      odata:"-"` // hidden entirely
}
```

> **Note:** You usually also want `gorm:"-"` (so GORM ignores it) and `json:"-"` (so the standard JSON encoder ignores it). The `odata:"-"` tag is what prevents the field from appearing in OData query processing and `$metadata`.

### `odata:"computed"` — Server-side computed field

A field tagged `odata:"computed"` has no backing database column. It stays in `metadata.Properties` (with the `Core.Computed` annotation) and is included in JSON responses, but:

| Operation | Behaviour |
|-----------|-----------|
| `$select=field` | ✅ Allowed — but the field is **not** added to the SQL `SELECT`, preventing database errors |
| `$filter=field eq ...` | ❌ Returns `400 Bad Request` |
| `$orderby=field` | ❌ Returns `400 Bad Request` |
| POST / PATCH with field | ❌ Returns `400 Bad Request` |

Populate computed fields in `ODataAfterReadEntityGeneric` or `ODataAfterReadCollectionGeneric` hooks:

```go
type Employee struct {
    ID          int    `json:"id"          gorm:"primaryKey"  odata:"key"`
    FirstName   string `json:"firstName"   odata:"required"`
    LastName    string `json:"lastName"    odata:"required"`
    DisplayName string `json:"displayName" gorm:"-"           odata:"computed"` // no DB column
}

// ODataAfterReadCollectionGeneric populates DisplayName for each employee.
func (Employee) ODataAfterReadCollectionGeneric(ctx context.Context, r *http.Request, opts *odata.QueryOptions, results interface{}) (interface{}, error) {
    if employees, ok := results.(*[]Employee); ok {
        for i := range *employees {
            e := &(*employees)[i]
            e.DisplayName = e.FirstName + " " + e.LastName
        }
    }
    return nil, nil
}

// ODataAfterReadEntityGeneric populates DisplayName for a single employee.
func (Employee) ODataAfterReadEntityGeneric(ctx context.Context, r *http.Request, opts *odata.QueryOptions, entity interface{}) (interface{}, error) {
    if e, ok := entity.(*Employee); ok {
        e.DisplayName = e.FirstName + " " + e.LastName
    }
    return nil, nil
}
```

### Difference between `auto` and `computed`

| | `odata:"auto"` | `odata:"computed"` |
|-|---------------|-------------------|
| Has database column | Yes | No |
| Added to SQL `SELECT` | Yes | No |
| Filterable / orderable | Yes | No |
| Client can provide on POST/PATCH | No | No |
| `Core.Computed` annotation | Yes | Yes |

Use `auto` for server-managed columns that exist in the database (e.g., `created_at`, `updated_at`).
Use `computed` for fields populated entirely in application code after the database query.

## Read Hooks and Query Options

Read hooks run alongside the entity metadata you define here. Implement `ODataBeforeReadCollectionGeneric` or `ODataBeforeReadEntityGeneric` to validate a read request before the query executes; returning an error aborts the request.

Best practices:

- **Use query filters for row-level security.** For tenant filters or soft-delete predicates, register an authorization policy that implements `QueryFilterProvider` (see [Authorization](authorization.md#row-level-security-with-query-filters)). The returned filter is combined with the client's `$filter` and stays in sync across pagination and `$count=true` requests.
- **Keep After hooks pure.** `ODataAfterReadEntityGeneric` and `ODataAfterReadCollectionGeneric` receive the materialized result *after* pagination and projections. Use them to redact or enrich the payload, but avoid additional database work to keep responses fast.

Example before-read hook that rejects requests without a tenant:

```go
// Requires: import "fmt"
func (Order) ODataBeforeReadCollectionGeneric(ctx context.Context, r *http.Request, opts *odata.QueryOptions) error {
    if r.Header.Get("X-Tenant-ID") == "" {
        return fmt.Errorf("missing tenant header")
    }
    return nil
}
```

Because the hook returns a scope, the filtered tenant query feeds directly into `$top/$skip` pagination, navigation property reads, and `$count` calculations without extra code.

## Configuring Search

By default, when `$search` is used, all string properties on an entity are searched.  You can limit
search to specific fields (including non-string fields) by tagging them `searchable`:

```go
type Product struct {
    ID          int     `json:"ID" odata:"key"`
    Name        string  `json:"Name" odata:"searchable"`           // Searchable
    Description string  `json:"Description" odata:"searchable"`    // Searchable
    Price       float64 `json:"Price" odata:"searchable"`          // Non-string — also searchable
    SKU         string  `json:"SKU"`                               // Not searchable
    Category    string  `json:"Category"`                          // Not searchable
}
```

Non-string fields tagged `searchable` are converted to their default string representation
(e.g. `42`, `3.14`, `true`) and searched as text.

### Boolean Operators

`$search` supports the OData boolean search grammar (§11.2.5.6):

| Syntax | Meaning |
|--------|---------|
| `$search=laptop` | Single term |
| `$search=laptop wireless` | Implicit AND — both terms must match |
| `$search=laptop AND wireless` | Explicit AND |
| `$search=laptop OR phone` | OR — either term must match |
| `$search=NOT phone` | NOT — term must not match |
| `$search="high performance"` | Phrase — exact consecutive substring |
| `$search=(laptop OR phone) AND wireless` | Grouped boolean expression |

Boolean operators (`AND`, `OR`, `NOT`) must be written in **uppercase** to be treated as operators;
lowercase `and`, `or`, `not` are treated as regular search terms.

### Search within related collections

Use nested `$search` to restrict the related collection independently of the parent:

- `/Categories?$expand=Products($search=laptop;$count=true;$top=5)` returns matching products, with the count before pagination.
- `/Categories?$expand=Products/$ref($search=laptop)` returns matching entity references.
- `/Categories?$expand=Products/$count($search=laptop)` returns only the matching count.

Nested search uses the related entity's configured in-memory matching rules after
its relationship and authorization filters. It does not use a database FTS index
or fetch unrelated entities. A search-only count therefore needs to evaluate the
matching candidates in memory; use an ordinary filtered count without search for
SQL aggregation. This currently supports ordinary JSON entity reads, not singleton
or directly addressed single-navigation responses.

### Fuzzy Matching

Configure fuzzy matching tolerance using the `fuzziness` parameter:

```go
type Product struct {
    Name  string `odata:"searchable"`             // fuzziness=1 by default — exact substring match
    Email string `odata:"searchable,fuzziness=2"` // 1 character difference allowed
    Tags  string `odata:"searchable,fuzziness=3"` // 2 character differences allowed
}
```

The fuzziness value determines how strict the in-memory match is:

| Value | Meaning |
|-------|---------|
| `fuzziness=1` | **Exact substring match** (default). The search term must appear verbatim inside the field. |
| `fuzziness=2` | Allows **1 character difference** (insertion, deletion, or substitution). |
| `fuzziness=N` | Allows **N-1 character differences**. Higher is more permissive. |

> **Note**: `fuzziness=1` is the strictest setting (exact match), not the loosest.
> Higher numbers make the match more tolerant of typos.

### Similarity-Based Matching

Configure similarity-based matching using the `similarity` parameter (value between 0.0 and 1.0):

```go
type User struct {
    ID       int    `json:"ID" odata:"key"`
    Name     string `odata:"searchable,similarity=0.8"`   // Must be at least 80% similar
    Email    string `odata:"searchable,similarity=0.9"`   // Must be at least 90% similar
    Username string `odata:"searchable,similarity=0.95"`  // Must be at least 95% similar
}
```

The similarity value represents the minimum similarity threshold:
- `similarity=0.95`: Field must be at least 95% similar to the search term
- `similarity=0.8`: Field must be at least 80% similar to the search term
- Similarity is calculated using normalized Levenshtein distance

**Important**: A field cannot have both `fuzziness` and `similarity` defined. You must choose one or the other. An error will be raised at startup if both are specified for the same field.

```go
// ❌ INVALID - Cannot use both fuzziness and similarity
type Product struct {
    Name string `odata:"searchable,fuzziness=2,similarity=0.8"`  // Error!
}

// ✅ VALID - Use either fuzziness or similarity
type Product struct {
    Name  string `odata:"searchable,fuzziness=2"`    // OK
    Email string `odata:"searchable,similarity=0.9"`  // OK
}
```

### Configuring the PostgreSQL FTS Language

When using PostgreSQL, the library builds `tsvector` indexes and runs `websearch_to_tsquery`
with a text-search configuration that controls stemming and stop-words.  The default is `"english"`.
To use a different language, pass `FTSLanguage` in `ServiceConfig`:

```go
svc, err := odata.NewServiceWithConfig(db, odata.ServiceConfig{
    FTSLanguage: "french",  // or "german", "simple", etc.
})
```

Use `"simple"` to disable stemming and stop-word removal entirely (treats every word as a literal lexeme).  This is useful when indexing data in multiple languages or when precision matters more than recall.


## Navigation-Only Entities

Sometimes an entity should not be accessible as a top-level entity set. For example, `OrderItems` makes semantic sense only within the context of their parent `Order`, not as a standalone resource. You can restrict direct access by implementing `IsAccessibleOnlyViaNavigation() bool` on your entity type:

```go
type OrderItem struct {
    ID      int    `json:"ID" gorm:"primaryKey" odata:"key"`
    OrderID int    `json:"OrderID"`
    Product string `json:"Product"`
    Qty     int    `json:"Quantity"`
}

// IsAccessibleOnlyViaNavigation prevents direct URL access to this entity set.
// Clients must navigate through a parent entity, e.g. GET /Orders(1)/Items.
func (OrderItem) IsAccessibleOnlyViaNavigation() bool {
    return true
}

type Order struct {
    ID    int         `json:"ID" gorm:"primaryKey" odata:"key"`
    Name  string      `json:"Name"`
    Items []OrderItem `json:"Items,omitempty" gorm:"foreignKey:OrderID"`
}
```

With this configuration:

- `GET /OrderItems` → **404 Not Found**
- `GET /OrderItems(1)` → **404 Not Found**
- `GET /Orders(1)/Items` → **200 OK** (navigation access through parent)

The entity type is still reflected in the OData `$metadata` document (so clients understand the data model), but `OrderItems` is excluded from the service document and the `EntityContainer` so clients are not misled into thinking direct access is possible.

## Entity Type Inheritance

go-odata supports OData entity type inheritance (OData v4.0, Section 10.2). A derived entity type extends a base entity type, inheriting all its properties and key definitions.

To declare a derived entity type, implement `ODataBaseType() string` returning the fully-qualified name of the base entity type:

```go
// Vehicle is the base entity type with a key and shared properties.
type Vehicle struct {
    ID   string `json:"ID" odata:"key"`
    Make string `json:"Make"`
}

// Car is a derived entity type that extends Vehicle.
// It only declares its own additional properties; the key is inherited from Vehicle.
type Car struct {
    NumDoors int32 `json:"NumDoors"`
}

// ODataBaseType declares the fully-qualified base type name.
// The namespace defaults to the service namespace (e.g. "MyService").
func (Car) ODataBaseType() string {
    return "MyService.Vehicle"
}
```

**Register both types:**

```go
if err := service.RegisterEntity(&Vehicle{}); err != nil {
    log.Fatal(err)
}
if err := service.RegisterEntity(&Car{}); err != nil {
    log.Fatal(err)
}
```

**Effect on the metadata document:**

- `Vehicle` is emitted with a `<Key>` element containing `ID`.
- `Car` is emitted with `BaseType="MyService.Vehicle"` and **no** `<Key>` element (the key is inherited from the base type).

```xml
<EntityType Name="Vehicle">
  <Key><PropertyRef Name="ID"/></Key>
  <Property Name="ID" Type="Edm.String" Nullable="false"/>
  <Property Name="Make" Type="Edm.String"/>
</EntityType>

<EntityType Name="Car" BaseType="MyService.Vehicle">
  <Property Name="NumDoors" Type="Edm.Int32"/>
</EntityType>
```

## Abstract Entity Types

Abstract entity types (OData v4.0, Section 10.2.1) serve as base types in a type hierarchy but cannot be instantiated directly. They are useful for defining shared structure and behaviour that concrete derived types must implement.

To mark an entity type as abstract, implement `IsAbstract() bool` returning `true`:

```go
// Vehicle is an abstract base type. It cannot be instantiated directly.
type Vehicle struct {
    ID   string `json:"ID" odata:"key"`
    Make string `json:"Make"`
}

// IsAbstract marks this type as abstract in the OData metadata document.
func (Vehicle) IsAbstract() bool {
    return true
}

// Car is a concrete derived type that extends the abstract Vehicle.
type Car struct {
    NumDoors int32 `json:"NumDoors"`
}

func (Car) ODataBaseType() string {
    return "MyService.Vehicle"
}
```

**Effect on the metadata document:**

The `Abstract="true"` attribute is emitted on the base type:

```xml
<EntityType Name="Vehicle" Abstract="true">
  <Key><PropertyRef Name="ID"/></Key>
  <Property Name="ID" Type="Edm.String" Nullable="false"/>
  <Property Name="Make" Type="Edm.String"/>
</EntityType>

<EntityType Name="Car" BaseType="MyService.Vehicle">
  <Property Name="NumDoors" Type="Edm.Int32"/>
</EntityType>
```

In the JSON CSDL format (`$metadata` with `Accept: application/json`), the abstract flag is represented as `"$Abstract": true`.

**Notes:**

- An abstract type must still define at least one key property (unless it is itself a derived type).
- Concrete derived types set `IsAbstract() bool` to `false` (or omit the method entirely).
- A type can be both abstract and a derived type by implementing both `IsAbstract()` and `ODataBaseType()`.

## PostgreSQL DateTimeOffset properties

For ordinary Go `time.Time` or `*time.Time` entity properties stored as PostgreSQL
`timestamptz`, go-odata renders the instant in UTC and evaluates date and time
components against UTC. This is independent of the PostgreSQL connection's
`TimeZone` and the Go process's local time zone. PostgreSQL does not retain
the input offset in a `timestamptz` column. Applications that need the original
offset should store it separately. This normalization does not change properties
mapped as `Edm.Date` or `Edm.TimeOfDay`, or custom GORM serializers.
