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
	"time"
	"unicode/utf8"

	_ "github.com/go-sql-driver/mysql"
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

type config struct {
	addr   string
	dbHost string
	dbPort string
	dbUser string
	dbPass string
	dbName string
	table  string
}

func loadConfig() config {
	return config{
		addr:   envOr("AUTOMATION_STATE_ADDR", ":10000"),
		dbHost: envOr("AUTOMATION_STATE_DB_HOST", "127.0.0.1"),
		dbPort: envOr("AUTOMATION_STATE_DB_PORT", "3306"),
		dbUser: envOr("AUTOMATION_STATE_DB_USER", "automation_state"),
		dbPass: envOr("AUTOMATION_STATE_DB_PASSWORD", ""),
		dbName: envOr("AUTOMATION_STATE_DB_NAME", "automation_state"),
		table:  envOr("AUTOMATION_STATE_TABLE", "automation_state"),
	}
}

func (c config) dsn() string {
	return fmt.Sprintf("%s:%s@tcp(%s:%s)/%s?parseTime=true&charset=utf8mb4"+
		"&timeout=10s&readTimeout=30s&writeTimeout=30s",
		c.dbUser, c.dbPass, c.dbHost, c.dbPort, c.dbName)
}

type store interface {
	set(key string, value []byte) error
	all() (map[string]json.RawMessage, error)
}

type stateStore struct {
	db    *sql.DB
	table string
}

func (s *stateStore) ensureTable(ctx context.Context) error {
	create := fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s (
			state_key   VARCHAR(255) NOT NULL PRIMARY KEY,
			state_value LONGTEXT     NOT NULL,
			updated_at  TIMESTAMP    NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		s.table)
	_, err := s.db.ExecContext(ctx, create)
	return err
}

func (s *stateStore) set(key string, value []byte) error {
	_, err := s.db.Exec(
		fmt.Sprintf("INSERT INTO %s (state_key, state_value) VALUES (?, ?) "+
			"ON DUPLICATE KEY UPDATE state_value = VALUES(state_value)", s.table),
		key, string(value))
	return err
}

func (s *stateStore) all() (map[string]json.RawMessage, error) {
	rows, err := s.db.Query(fmt.Sprintf("SELECT state_key, state_value FROM %s", s.table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	state := make(map[string]json.RawMessage)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		state[k] = json.RawMessage(v)
	}
	return state, rows.Err()
}

type server struct {
	store store
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if !s.applyPost(w, r) {
			return
		}
	}
	s.writeState(w, r)
}

func (s *server) applyPost(w http.ResponseWriter, r *http.Request) bool {
	var body struct {
		StateKey   string          `json:"state_key"`
		StateValue json.RawMessage `json:"state_value"`
	}
	const maxBodyBytes = 1 << 20
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err := dec.Decode(&body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w,
				fmt.Sprintf("request body too large: limit is %d bytes", maxBodyBytes),
				http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, "invalid JSON body: "+err.Error(), http.StatusBadRequest)
		return false
	}
	if body.StateKey == "" {
		http.Error(w, "state_key is required", http.StatusBadRequest)
		return false
	}
	const maxKeyLen = 255
	if n := utf8.RuneCountInString(body.StateKey); n > maxKeyLen {
		http.Error(w,
			fmt.Sprintf("state_key is too long: %d characters, limit is %d", n, maxKeyLen),
			http.StatusBadRequest)
		return false
	}
	if len(body.StateValue) == 0 {
		http.Error(w, "state_value is required", http.StatusBadRequest)
		return false
	}
	if err := s.store.set(body.StateKey, body.StateValue); err != nil {
		http.Error(w, "failed to store state: "+err.Error(), http.StatusInternalServerError)
		return false
	}
	return true
}

func (s *server) writeState(w http.ResponseWriter, r *http.Request) {
	state, err := s.store.all()
	if err != nil {
		http.Error(w, "failed to read state: "+err.Error(), http.StatusInternalServerError)
		return
	}
	data, err := json.Marshal(state)
	if err != nil {
		http.Error(w, "failed to encode state: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if _, err := w.Write(data); err != nil {
		log.Printf("write state response: %v", err)
	}
}

func main() {
	cfg := loadConfig()

	db, err := sql.Open("mysql", cfg.dsn())
	if err != nil {
		log.Fatalf("invalid DB configuration: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	st := &stateStore{db: db, table: cfg.table}
	if err := waitReady(db, st, 30*time.Second); err != nil {
		log.Fatalf("could not reach MariaDB / ensure table: %v", err)
	}

	srv := &server{store: st}
	http.HandleFunc("/", srv.handle)
	log.Printf("automationstate listening on %s (db %s:%s/%s, table %s)",
		cfg.addr, cfg.dbHost, cfg.dbPort, cfg.dbName, cfg.table)
	if err := newHTTPServer(cfg.addr).ListenAndServe(); err != nil {
		log.Fatalf("server error: %v", err)
	}
}

func newHTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}

func waitReady(db *sql.DB, st *stateStore, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		err := db.PingContext(ctx)
		if err == nil {
			err = st.ensureTable(ctx)
		}
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return fmt.Errorf("db unreachable for %s: %w", timeout, lastErr)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
