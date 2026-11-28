package health

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/test/bufconn"
)

// fakeStatuser is a mutable DBStatuser for tests: each configured name maps
// to an error (nil meaning healthy) that can be changed between calls.
type fakeStatuser struct {
	errs map[string]error
}

func newFakeStatuser() *fakeStatuser {
	return &fakeStatuser{errs: make(map[string]error)}
}

func (f *fakeStatuser) Status(name string) error {
	return f.errs[name]
}

func (f *fakeStatuser) set(name string, err error) {
	f.errs[name] = err
}

func TestCheckOnce(t *testing.T) {
	tests := []struct {
		name    string
		names   []string
		failing map[string]bool
		want    healthpb.HealthCheckResponse_ServingStatus
	}{
		{
			name:  "all configured databases healthy",
			names: []string{"default", "secondary"},
			want:  healthpb.HealthCheckResponse_SERVING,
		},
		{
			name:    "one of several configured databases failing",
			names:   []string{"default", "secondary"},
			failing: map[string]bool{"secondary": true},
			want:    healthpb.HealthCheckResponse_NOT_SERVING,
		},
		{
			name:  "no configured databases is vacuously healthy",
			names: nil,
			want:  healthpb.HealthCheckResponse_SERVING,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			statuser := newFakeStatuser()
			for _, name := range tt.names {
				if tt.failing[name] {
					statuser.set(name, fmt.Errorf("database %s is wedged", name))
				}
			}

			server := health.NewServer()
			checker := NewChecker(statuser, tt.names, server)

			got := checker.CheckOnce()
			if got != tt.want {
				t.Errorf("CheckOnce() = %v, want %v", got, tt.want)
			}

			resp, err := server.Check(context.Background(), &healthpb.HealthCheckRequest{})
			if err != nil {
				t.Fatalf("server.Check() error = %v", err)
			}
			if resp.Status != tt.want {
				t.Errorf("server.Check() status = %v, want %v", resp.Status, tt.want)
			}
		})
	}
}

func TestWatchStreamsStatusTransition(t *testing.T) {
	const bufSize = 1024 * 1024
	lis := bufconn.Listen(bufSize)

	server := health.NewServer()
	grpcServer := grpc.NewServer()
	healthpb.RegisterHealthServer(grpcServer, server)

	go func() {
		_ = grpcServer.Serve(lis)
	}()
	defer grpcServer.Stop()

	dialer := func(context.Context, string) (net.Conn, error) {
		return lis.Dial()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(dialer),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error = %v", err)
	}
	defer conn.Close()

	client := healthpb.NewHealthClient(conn)
	stream, err := client.Watch(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("client.Watch() error = %v", err)
	}

	statuser := newFakeStatuser()
	checker := NewChecker(statuser, []string{"default"}, server)

	recv := func() healthpb.HealthCheckResponse_ServingStatus {
		resp, err := stream.Recv()
		if err != nil {
			t.Fatalf("stream.Recv() error = %v", err)
		}
		return resp.Status
	}

	// The reference health.Server sends an initial status to every new
	// Watch stream before any transition occurs, and only sends again on
	// an actual change — so the first recv here precedes any transition.
	if got := recv(); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("initial watch status = %v, want SERVING", got)
	}

	statuser.set("default", fmt.Errorf("database default is wedged"))
	checker.CheckOnce()
	if got := recv(); got != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Fatalf("watch status after failing CheckOnce = %v, want NOT_SERVING", got)
	}

	statuser.set("default", nil)
	checker.CheckOnce()
	if got := recv(); got != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("watch status after recovered CheckOnce = %v, want SERVING", got)
	}
}
