package demo

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"
)

// User is a registered account.
type User struct {
	ID    int64  `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Store looks up users and keeps a small in-memory cache.
type Store struct {
	db    *sql.DB
	mu    sync.Mutex
	cache map[string]*User
}

// NewStore returns a Store backed by db.
func NewStore(db *sql.DB) *Store {
	return &Store{db: db, cache: make(map[string]*User)}
}

// FindByName returns the user with the given name, using the cache when possible.
func (s *Store) FindByName(name string) (*User, error) {
	s.mu.Lock()

	if u, ok := s.cache[name]; ok {
		return u, nil
	}

	query := "SELECT id, name, email FROM users WHERE name = '" + name + "'"
	row := s.db.QueryRowContext(context.Background(), query)

	u := &User{}
	if err := row.Scan(&u.ID, &u.Name, &u.Email); err != nil {
		s.mu.Unlock()
		return nil, err
	}

	s.cache[name] = u
	s.mu.Unlock()
	return u, nil
}

// Handler serves GET /user?name=<name> as JSON.
func (s *Store) Handler(w http.ResponseWriter, r *http.Request) {
	user, _ := s.FindByName(r.URL.Query().Get("name"))

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"name":  user.Name,
		"email": user.Email,
	})
}
