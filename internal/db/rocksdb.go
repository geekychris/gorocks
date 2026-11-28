package db

import (
	"fmt"
	"sync"

	"github.com/linxGnu/grocksdb"
)

// KeyValuePair represents a key-value pair with optional error
type KeyValuePair struct {
	Key   string
	Value []byte
	Err   error
}

type RocksDB struct {
	db     *grocksdb.DB
	ro     *grocksdb.ReadOptions
	wo     *grocksdb.WriteOptions
	mu     sync.RWMutex
	closed bool
}

func NewRocksDB(path string) (*RocksDB, error) {
	opts := grocksdb.NewDefaultOptions()
	opts.SetCreateIfMissing(true)

	db, err := grocksdb.OpenDb(opts, path)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	return &RocksDB{
		db: db,
		ro: grocksdb.NewDefaultReadOptions(),
		wo: grocksdb.NewDefaultWriteOptions(),
	}, nil
}

// probeKey is a sentinel key used by Probe to verify the database is open
// and writable without disturbing any caller's data.
const probeKey = "__gorocks_health_probe__"

// Probe verifies the database is open and writable by performing a Put
// followed by a Delete of a sentinel key. It returns the first error
// encountered, if any. Probe holds mu for its full duration so it cannot
// race with Close: either Probe completes its Put/Delete before Close
// destroys the underlying handles, or it observes closed and returns
// immediately.
func (r *RocksDB) Probe() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return fmt.Errorf("database is closed")
	}

	if err := r.db.Put(r.wo, []byte(probeKey), []byte{}); err != nil {
		return fmt.Errorf("probe failed to write: %w", err)
	}
	if err := r.db.Delete(r.wo, []byte(probeKey)); err != nil {
		return fmt.Errorf("probe failed to delete: %w", err)
	}
	return nil
}

// Checkpoint creates a consistent, independent on-disk copy of the database
// at dir. dir must not already exist; RocksDB creates it. The resulting
// checkpoint remains valid even as the live database continues to receive
// writes.
func (r *RocksDB) Checkpoint(dir string) error {
	cp, err := r.db.NewCheckpoint()
	if err != nil {
		return fmt.Errorf("failed to create checkpoint object: %w", err)
	}
	defer cp.Destroy()

	if err := cp.CreateCheckpoint(dir, 0); err != nil {
		return fmt.Errorf("failed to create checkpoint at %s: %w", dir, err)
	}
	return nil
}

// Close marks the database closed and destroys its handles. It holds mu for
// its full duration, matching Probe, so the two can never run concurrently.
func (r *RocksDB) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.closed = true
	r.ro.Destroy()
	r.wo.Destroy()
	r.db.Close()
}

func (r *RocksDB) Put(key string, value []byte) error {
	return r.db.Put(r.wo, []byte(key), value)
}

func (r *RocksDB) Get(key string) ([]byte, bool, error) {
	slice, err := r.db.Get(r.ro, []byte(key))
	if err != nil {
		return nil, false, fmt.Errorf("failed to get key: %w", err)
	}
	defer slice.Free()

	// A key stored with an empty value exists; only a missing key does not.
	if !slice.Exists() {
		return nil, false, nil
	}

	value := make([]byte, slice.Size())
	copy(value, slice.Data())
	return value, true, nil
}

func (r *RocksDB) Delete(key string) error {
	return r.db.Delete(r.wo, []byte(key))
}
func (r *RocksDB) GetByPrefix(prefix string) chan KeyValuePair {
	ch := make(chan KeyValuePair)

	go func() {
		defer close(ch)

		it := r.db.NewIterator(r.ro)
		defer it.Close()

		prefixBytes := []byte(prefix)
		for it.Seek(prefixBytes); it.Valid(); it.Next() {
			key := it.Key()
			if !hasPrefix(key.Data(), prefixBytes) {
				key.Free()
				break
			}

			value := it.Value()
			keyStr := string(key.Data())
			valueData := make([]byte, value.Size())
			copy(valueData, value.Data())

			key.Free()
			value.Free()

			ch <- KeyValuePair{
				Key:   keyStr,
				Value: valueData,
			}
		}

		if err := it.Err(); err != nil {
			ch <- KeyValuePair{Err: fmt.Errorf("iterator error: %w", err)}
		}
	}()

	return ch
}

func (r *RocksDB) GetMultiple(keys []string) chan KeyValuePair {
	ch := make(chan KeyValuePair)

	go func() {
		defer close(ch)

		for _, key := range keys {
			value, exists, err := r.Get(key)
			if err != nil {
				ch <- KeyValuePair{
					Key: key,
					Err: err,
				}
				continue
			}

			if !exists {
				continue
			}

			ch <- KeyValuePair{
				Key:   key,
				Value: value,
			}
		}
	}()

	return ch
}

func hasPrefix(s, prefix []byte) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		if s[i] != prefix[i] {
			return false
		}
	}
	return true
}
