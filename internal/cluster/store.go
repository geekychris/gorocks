package cluster

// Store is the state machine that the Raft-replicated log is applied to. It
// is implemented in production by an adapter over the existing DBManager
// (internal/db.RaftStore); keeping this interface free of any dependency
// outside the standard library lets the consensus/election/failover logic
// in this package be tested against an in-memory fake with no RocksDB/cgo
// dependency.
type Store interface {
	ApplyPut(databaseName, key string, value []byte) error
	ApplyDelete(databaseName, key string) error

	// Snapshot writes the store's full state to dir, which does not yet
	// exist. It is called by the FSM while producing a Raft snapshot.
	Snapshot(dir string) error

	// Restore replaces the store's current state with the state previously
	// written to dir by Snapshot. It is called by the FSM when installing a
	// Raft snapshot, including on startup when restoring from disk.
	Restore(dir string) error
}
