package cluster

// Command is the payload applied to every node's Store via the Raft log. It
// is JSON-encoded (rather than gob) so log and snapshot contents stay easy
// to inspect while debugging a cluster.
type Command struct {
	// Op is "put" or "delete".
	Op           string `json:"op"`
	DatabaseName string `json:"database_name"`
	Key          string `json:"key"`
	Value        []byte `json:"value,omitempty"`
}

const (
	OpPut    = "put"
	OpDelete = "delete"
)
