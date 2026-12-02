// Command hello is the demo app of the App platform API: it follows the
// contract every app follows (configuration from the environment, logs on
// stdout, /healthz and /readyz, graceful shutdown on SIGTERM) and reports
// whether it reaches its database. See docs/compositions/app.md.
//
// It counts its visits in a table that `hello migrate` creates: the App's
// migrate task, which runs before a new version rolls out. `hello cleanup`
// deletes the visits older than a day: a scheduled component.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatalf("cannot open the database: %v", err)
	}
	defer db.Close()

	if len(os.Args) > 1 {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := task(ctx, db, os.Args[1]); err != nil {
			log.Fatalf("%s: %v", os.Args[1], err)
		}
		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		out := map[string]any{"app": "hello"}
		var name string
		if err := db.QueryRowContext(r.Context(), "select current_database()").Scan(&name); err != nil {
			out["database"] = "error: " + err.Error()
		} else {
			out["database"] = name
		}
		// Needs the table hello migrate creates.
		var visits int64
		if err := db.QueryRowContext(r.Context(), "insert into visits default values returning (select count(*) + 1 from visits)").Scan(&visits); err != nil {
			out["visits"] = "error: " + err.Error()
		} else {
			out["visits"] = visits
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})

	srv := &http.Server{Addr: ":" + port(), Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("listening on %s", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	log.Print("shutting down")
	_ = srv.Shutdown(ctx)
}

func port() string {
	if p := os.Getenv("PORT"); p != "" {
		return p
	}
	return "8080"
}

// task runs a one-off command and exits: migrate (spec.migrate) or cleanup
// (a scheduled component).
func task(ctx context.Context, db *sql.DB, name string) error {
	switch name {
	case "migrate":
		// To see a failed migration: the components keep the image they run.
		if os.Getenv("MIGRATE_FAIL") == "true" {
			return errors.New("failing on purpose (MIGRATE_FAIL=true)")
		}
		if _, err := db.ExecContext(ctx, `create table if not exists visits (
			id bigint generated always as identity primary key,
			at timestamptz not null default now())`); err != nil {
			return err
		}
		log.Print("migrate: the visits table exists")
		return nil
	case "cleanup":
		res, err := db.ExecContext(ctx, "delete from visits where at < now() - interval '1 day'")
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		log.Printf("cleanup: deleted %d visits older than a day", n)
		return nil
	}
	return fmt.Errorf("unknown command %q: migrate or cleanup", name)
}
