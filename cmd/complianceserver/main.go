package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/nlstn/go-odata"
	"github.com/nlstn/go-odata/cmd/complianceserver/entities"
	odatasqlite "github.com/nlstn/go-odata/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/driver/sqlserver"
	"gorm.io/gorm"
)

// Db is the global database instance used throughout the compliance server
var Db *gorm.DB

func main() {
	// Parse command-line flags
	dbType := flag.String("db", "sqlite", "Database type: sqlite, postgres, mariadb, mysql, or mssql")
	dbDSN := flag.String("dsn", "", "Database DSN (connection string). For postgres, use postgresql://... format. For mariadb/mysql, use username:password@tcp(host:port)/dbname. For mssql, use sqlserver://username:password@host:port?database=dbname. For sqlite, use file path")
	port := flag.String("port", "9090", "Port to listen on")
	flag.Parse()

	// Determine database configuration
	var err error

	switch *dbType {
	case "sqlite":
		dsn := "/tmp/go-odata-compliance.db"
		if *dbDSN != "" {
			dsn = *dbDSN
		}

		Db, err = gorm.Open(sqlite.Open(dsn), &gorm.Config{})
		if err != nil {
			log.Fatal("Failed to connect to SQLite database:", err)
		}
		if err := odatasqlite.Configure(Db); err != nil {
			log.Fatal("Failed to configure SQLite for OData:", err)
		}

		fmt.Println("📦 Using SQLite database:", dsn)

	case "postgres":
		dsn := *dbDSN
		if dsn == "" {
			// Check for environment variable as fallback
			dsn = os.Getenv("DATABASE_URL")
			if dsn == "" {
				log.Fatal("PostgreSQL DSN required. Use -dsn flag or set DATABASE_URL environment variable")
			}
		}

		Db, err = gorm.Open(postgres.Open(dsn), &gorm.Config{})
		if err != nil {
			log.Fatal("Failed to connect to PostgreSQL database:", err)
		}
		fmt.Println("🐘 Using PostgreSQL database")

	case "mariadb":
		dsn := *dbDSN
		if dsn == "" {
			// Check for environment variable as fallback
			dsn = os.Getenv("MARIADB_DSN")
			if dsn == "" {
				log.Fatal("MariaDB DSN required. Use -dsn flag or set MARIADB_DSN environment variable")
			}
		}

		Db, err = gorm.Open(mysql.Open(dsn), &gorm.Config{})
		if err != nil {
			log.Fatal("Failed to connect to MariaDB database:", err)
		}
		fmt.Println("🐬 Using MariaDB database")

	case "mysql":
		dsn := *dbDSN
		if dsn == "" {
			// Check for environment variable as fallback
			dsn = os.Getenv("MYSQL_DSN")
			if dsn == "" {
				log.Fatal("MySQL DSN required. Use -dsn flag or set MYSQL_DSN environment variable")
			}
		}

		Db, err = gorm.Open(mysql.Open(dsn), &gorm.Config{})
		if err != nil {
			log.Fatal("Failed to connect to MySQL database:", err)
		}
		fmt.Println("🐬 Using MySQL database")

	case "mssql":
		dsn := *dbDSN
		if dsn == "" {
			dsn = os.Getenv("MSSQL_DSN")
			if dsn == "" {
				log.Fatal("MSSQL DSN required. Use -dsn flag or set MSSQL_DSN environment variable")
			}
		}

		Db, err = gorm.Open(sqlserver.Open(dsn), &gorm.Config{})
		if err != nil {
			log.Fatal("Failed to connect to MSSQL database:", err)
		}
		fmt.Println("🪟 Using MSSQL database")

	default:
		log.Fatalf("Unsupported database type: %s. Use 'sqlite', 'postgres', 'mariadb', 'mysql', or 'mssql'", *dbType)
	}

	// Initialize database with sample data
	// This handles the initial migration and seeding in one step
	if err := seedDatabase(Db); err != nil {
		log.Fatal("Failed to initialize database:", err)
	}

	// Create OData service
	service, err := odata.NewService(Db)
	if err != nil {
		log.Fatalf("Failed to create service: %v", err)
	}

	if err := service.SetNamespace("ComplianceService"); err != nil {
		log.Fatal("Failed to set service namespace:", err)
	}

	if err := service.SetSchemaVersion("1.0"); err != nil {
		log.Fatal("Failed to set schema version:", err)
	}

	if err := service.RegisterEntity(&entities.HierarchyNode{}); err != nil {
		log.Fatal(err)
	}
	if err := service.RegisterEntityAnnotation("HierarchyNodes", "Org.OData.Aggregation.V1.RecursiveHierarchy#Tree", map[string]interface{}{"NodeProperty": map[string]interface{}{"$PropertyPath": "ID"}, "ParentNavigationProperty": map[string]interface{}{"$NavigationPropertyPath": "Parent"}}); err != nil {
		log.Fatal(err)
	}
	// Register the Category, Product and ProductDescription entities
	if err := service.RegisterEntity(&entities.Category{}); err != nil {
		log.Fatal("Failed to register Category entity:", err)
	}
	if err := service.RegisterEntity(&entities.Product{}); err != nil {
		log.Fatal("Failed to register Product entity:", err)
	}
	if err := service.RegisterEntityAnnotation("Products", "Org.OData.Core.V1.Description", "Product catalog fixture"); err != nil {
		log.Fatal(err)
	}
	if err := service.RegisterEntityAnnotation("Products", "Org.OData.Core.V1.Description#Short", "Product fixture"); err != nil {
		log.Fatal(err)
	}

	if err := service.RegisterPropertyAnnotation("Products", "Name", "Org.OData.Core.V1.LongDescription", "The customer-facing product name used in catalog listings and search results."); err != nil {
		log.Fatal("Failed to register Product Name long description:", err)
	}
	if err := service.RegisterPropertyAnnotation("Products", "Name", "Org.OData.Validation.V1.Pattern", `^[A-Za-z0-9][A-Za-z0-9 -]{0,99}$`); err != nil {
		log.Fatal("Failed to register Product Name validation pattern:", err)
	}
	if err := service.RegisterEntity(&entities.ProductDescription{}); err != nil {
		log.Fatal("Failed to register ProductDescription entity:", err)
	}

	if err := service.EnableChangeTracking("Products"); err != nil {
		log.Fatal("Failed to enable change tracking for Products:", err)
	}

	// Register the CompanyInfo singleton
	if err := service.RegisterSingleton(&entities.CompanyInfo{}, "Company"); err != nil {
		log.Fatal("Failed to register Company singleton:", err)
	}

	// Register the MediaItem entity for media entity compliance testing
	if err := service.RegisterEntity(&entities.MediaItem{}); err != nil {
		log.Fatal("Failed to register MediaItem entity:", err)
	}

	// Register the ReadOnlyItem entity for capability restriction tests
	if err := service.RegisterEntity(&entities.ReadOnlyItem{}); err != nil {
		log.Fatal("Failed to register ReadOnlyItem entity:", err)
	}

	// Register a dedicated decimal entity for numeric compliance checks.
	if err := service.RegisterEntity(&entities.DecimalSample{}); err != nil {
		log.Fatal("Failed to register DecimalSample entity:", err)
	}

	if err := service.RegisterEntitySetAnnotation("ReadOnlyItems",
		"Org.OData.Capabilities.V1.InsertRestrictions",
		map[string]interface{}{"Insertable": false}); err != nil {
		log.Fatal("Failed to register ReadOnlyItems insert restrictions:", err)
	}
	if err := service.RegisterEntitySetAnnotation("ReadOnlyItems",
		"Org.OData.Capabilities.V1.UpdateRestrictions",
		map[string]interface{}{"Updatable": false}); err != nil {
		log.Fatal("Failed to register ReadOnlyItems update restrictions:", err)
	}
	if err := service.RegisterEntitySetAnnotation("ReadOnlyItems",
		"Org.OData.Capabilities.V1.DeleteRestrictions",
		map[string]interface{}{"Deletable": false}); err != nil {
		log.Fatal("Failed to register ReadOnlyItems delete restrictions:", err)
	}
	if err := service.RegisterEntitySetAnnotation("ReadOnlyItems",
		"Org.OData.Capabilities.V1.FilterRestrictions",
		map[string]interface{}{"Filterable": false}); err != nil {
		log.Fatal("Failed to register ReadOnlyItems filter restrictions:", err)
	}
	if err := service.RegisterEntitySetAnnotation("ReadOnlyItems",
		"Org.OData.Capabilities.V1.SortRestrictions",
		map[string]interface{}{"Sortable": false}); err != nil {
		log.Fatal("Failed to register ReadOnlyItems sort restrictions:", err)
	}
	if err := service.RegisterEntitySetAnnotation("ReadOnlyItems",
		"Org.OData.Capabilities.V1.ExpandRestrictions",
		map[string]interface{}{"Expandable": false}); err != nil {
		log.Fatal("Failed to register ReadOnlyItems expand restrictions:", err)
	}
	if err := service.RegisterEntitySetAnnotation("ReadOnlyItems",
		"Org.OData.Capabilities.V1.CountRestrictions",
		map[string]interface{}{"Countable": false}); err != nil {
		log.Fatal("Failed to register ReadOnlyItems count restrictions:", err)
	}
	if err := service.RegisterEntitySetAnnotation("ReadOnlyItems",
		"Org.OData.Capabilities.V1.SearchRestrictions",
		map[string]interface{}{"Searchable": false}); err != nil {
		log.Fatal("Failed to register ReadOnlyItems search restrictions:", err)
	}
	if err := service.RegisterEntitySetAnnotation("ReadOnlyItems",
		"Org.OData.Capabilities.V1.SelectSupport",
		map[string]interface{}{"Supported": false}); err != nil {
		log.Fatal("Failed to register ReadOnlyItems select support:", err)
	}
	if err := service.RegisterEntitySetAnnotation("Products",
		"Org.OData.Capabilities.V1.ReadRestrictions",
		map[string]interface{}{"Readable": true}); err != nil {
		log.Fatal("Failed to register Products read restrictions:", err)
	}
	if err := service.RegisterEntitySetAnnotation("Products",
		"Org.OData.Capabilities.V1.ChangeTracking",
		map[string]interface{}{"Supported": true}); err != nil {
		log.Fatal("Failed to register Products change tracking capability:", err)
	}
	if err := service.RegisterEntitySetAnnotation("Products",
		"Org.OData.Core.V1.OptimisticConcurrency",
		[]interface{}{map[string]interface{}{"$PropertyPath": "Version"}}); err != nil {
		log.Fatal("Failed to register Products optimistic concurrency:", err)
	}

	// Register functions for compliance testing
	registerFunctions(service, Db)

	// Register actions for compliance testing
	registerActions(service, Db)

	// Register reseed action for compliance testing
	registerReseedAction(service, Db)

	// Enable asynchronous processing for compliance testing
	if err := service.EnableAsyncProcessing(odata.AsyncConfig{
		MonitorPathPrefix:    "/$async/jobs/",
		DefaultRetryInterval: 2 * time.Second,
		JobRetention:         5 * time.Minute,
	}); err != nil {
		log.Fatal("Failed to enable async processing:", err)
	}

	// Start the HTTP server with the OData service directly (not through ServeMux)
	// This prevents http.ServeMux from normalizing paths (removing duplicate slashes)
	// which is important for OData compliance testing
	fmt.Println("🚀 Compliance server starting...")
	fmt.Println("Service endpoints:")
	fmt.Printf("  Service Document:     http://localhost:%s/\n", *port)
	fmt.Printf("  Metadata (XML):       http://localhost:%s/$metadata\n", *port)
	fmt.Printf("  Metadata (JSON):      http://localhost:%s/$metadata?$format=json\n", *port)
	fmt.Printf("  Categories:           http://localhost:%s/Categories\n", *port)
	fmt.Printf("  Products:             http://localhost:%s/Products\n", *port)
	fmt.Printf("  ProductDescriptions:  http://localhost:%s/ProductDescriptions\n", *port)
	fmt.Printf("  Company (Singleton):  http://localhost:%s/Company\n", *port)
	fmt.Printf("  Async Monitor:        http://localhost:%s/$async/jobs/{jobID}\n", *port)
	fmt.Println()
	fmt.Println("Compliance Testing:")
	fmt.Printf("  POST http://localhost:%s/Reseed  (Resets database to default state)\n", *port)
	fmt.Println()
	fmt.Println("Asynchronous Processing:")
	fmt.Println("  Use 'Prefer: respond-async' header to enable async processing")
	fmt.Println("  Status monitors available at /$async/jobs/{jobID}")
	fmt.Println()

	if err := http.ListenAndServe(":"+*port, newReseedGate(service)); err != nil {
		log.Fatal("Server failed:", err)
	}
}
