// Package state persists public session IDs and their current account-backed
// generation. ACP transcripts and the migration journal live in memory/cold
// files, not here.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
)

var bucketSessions = []byte("sessions")

// ConfigOp is a non-secret session configuration mutation replayed after a
// migration (model, mode, config options).
type ConfigOp struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// SessionRecord maps a stable client-visible ID to its latest upstream session.
type SessionRecord struct {
	ID          string     `json:"id"`
	AccountID   string     `json:"account_id"`
	UpstreamID  string     `json:"upstream_id"`
	Generation  int        `json:"generation"`
	Cwd         string     `json:"cwd,omitempty"`
	Title       string     `json:"title,omitempty"`
	HasPrompted bool       `json:"has_prompted,omitempty"`
	ConfigOps   []ConfigOp `json:"config_ops,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// Store wraps bbolt. All methods are safe for concurrent use.
type Store struct {
	db *bolt.DB
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open state db: %w", err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucketIfNotExists(bucketSessions)
		return err
	}); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) SaveSession(rec *SessionRecord) error {
	if rec == nil || rec.ID == "" {
		return errors.New("session record requires an ID")
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketSessions).Put([]byte(rec.ID), data)
	})
}

func (s *Store) GetSession(id string) (*SessionRecord, error) {
	var rec *SessionRecord
	err := s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucketSessions).Get([]byte(id))
		if v == nil {
			return errNotFound
		}
		var out SessionRecord
		if err := json.Unmarshal(v, &out); err != nil {
			return err
		}
		rec = &out
		return nil
	})
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	return rec, err
}

func (s *Store) DeleteSession(id string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketSessions).Delete([]byte(id))
	})
}

func (s *Store) ListSessions() ([]*SessionRecord, error) {
	var out []*SessionRecord
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketSessions).ForEach(func(k, v []byte) error {
			if v == nil {
				return nil
			}
			var rec SessionRecord
			if err := json.Unmarshal(v, &rec); err != nil {
				return err
			}
			out = append(out, &rec)
			return nil
		})
	})
	return out, err
}

var errNotFound = errors.New("not found")
