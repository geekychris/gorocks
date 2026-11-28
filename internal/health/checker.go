// Package health drives the overall ("") grpc.health.v1.Health status based
// on whether a configured set of RocksDB databases are open and writable.
package health

import (
	"context"
	"time"

	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

// DBStatuser reports whether a named database is open and writable.
// A nil error means healthy; any non-nil error means the database is not
// usable.
type DBStatuser interface {
	Status(name string) error
}

// Checker periodically evaluates the health of a fixed set of configured
// database names and reports the aggregate result to a grpc-go health
// server under the overall ("") service entry.
type Checker struct {
	statuser DBStatuser
	names    []string
	server   *health.Server
}

// NewChecker creates a Checker that reports to server based on the status
// of each of names, as reported by statuser.
func NewChecker(statuser DBStatuser, names []string, server *health.Server) *Checker {
	return &Checker{
		statuser: statuser,
		names:    names,
		server:   server,
	}
}

// CheckOnce evaluates the status of every configured name, updates the
// grpc-go health server's overall serving status accordingly, and returns
// the status it set.
func (c *Checker) CheckOnce() healthpb.HealthCheckResponse_ServingStatus {
	status := healthpb.HealthCheckResponse_SERVING

	for _, name := range c.names {
		if err := c.statuser.Status(name); err != nil {
			status = healthpb.HealthCheckResponse_NOT_SERVING
			break
		}
	}

	c.server.SetServingStatus("", status)
	return status
}

// Run calls CheckOnce on every tick of interval until ctx is done. Callers
// that want an initial status set before Run's first tick should call
// CheckOnce themselves beforehand.
func (c *Checker) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.CheckOnce()
		}
	}
}
