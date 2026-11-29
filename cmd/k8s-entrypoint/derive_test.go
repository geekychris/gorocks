package main

import "testing"

func TestDeriveIdentity(t *testing.T) {
	t.Run("valid", func(t *testing.T) {
		cases := []struct {
			name        string
			podName     string
			serviceName string
			replicas    int
			port        int
			want        Identity
		}{
			{
				name:        "middle ordinal of three",
				podName:     "gorocks-1",
				serviceName: "gorocks",
				replicas:    3,
				port:        7000,
				want: Identity{
					NodeID:   "gorocks-1",
					BindAddr: "gorocks-1.gorocks:7000",
					Peers:    "gorocks-0=gorocks-0.gorocks:7000,gorocks-1=gorocks-1.gorocks:7000,gorocks-2=gorocks-2.gorocks:7000",
				},
			},
			{
				name:        "first ordinal of three",
				podName:     "gorocks-0",
				serviceName: "gorocks",
				replicas:    3,
				port:        7000,
				want: Identity{
					NodeID:   "gorocks-0",
					BindAddr: "gorocks-0.gorocks:7000",
					Peers:    "gorocks-0=gorocks-0.gorocks:7000,gorocks-1=gorocks-1.gorocks:7000,gorocks-2=gorocks-2.gorocks:7000",
				},
			},
			{
				name:        "last ordinal of three",
				podName:     "gorocks-2",
				serviceName: "gorocks",
				replicas:    3,
				port:        7000,
				want: Identity{
					NodeID:   "gorocks-2",
					BindAddr: "gorocks-2.gorocks:7000",
					Peers:    "gorocks-0=gorocks-0.gorocks:7000,gorocks-1=gorocks-1.gorocks:7000,gorocks-2=gorocks-2.gorocks:7000",
				},
			},
			{
				name:        "single replica",
				podName:     "gorocks-0",
				serviceName: "gorocks",
				replicas:    1,
				port:        7000,
				want: Identity{
					NodeID:   "gorocks-0",
					BindAddr: "gorocks-0.gorocks:7000",
					Peers:    "gorocks-0=gorocks-0.gorocks:7000",
				},
			},
			{
				name:        "middle ordinal of five",
				podName:     "gorocks-4",
				serviceName: "gorocks",
				replicas:    5,
				port:        7000,
				want: Identity{
					NodeID:   "gorocks-4",
					BindAddr: "gorocks-4.gorocks:7000",
					Peers:    "gorocks-0=gorocks-0.gorocks:7000,gorocks-1=gorocks-1.gorocks:7000,gorocks-2=gorocks-2.gorocks:7000,gorocks-3=gorocks-3.gorocks:7000,gorocks-4=gorocks-4.gorocks:7000",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := deriveIdentity(tc.podName, tc.serviceName, tc.replicas, tc.port)
				if err != nil {
					t.Fatalf("deriveIdentity(%q, %q, %d, %d) returned error: %v", tc.podName, tc.serviceName, tc.replicas, tc.port, err)
				}
				if got != tc.want {
					t.Fatalf("deriveIdentity(%q, %q, %d, %d) = %+v, want %+v", tc.podName, tc.serviceName, tc.replicas, tc.port, got, tc.want)
				}
			})
		}

		// Every ordinal of the same replica count must agree on the exact
		// same --raft-peers value -- that's what lets every pod start with
		// an identical, non-hand-maintained peer list.
		a, err := deriveIdentity("gorocks-0", "gorocks", 3, 7000)
		if err != nil {
			t.Fatalf("deriveIdentity for ordinal 0 returned error: %v", err)
		}
		b, err := deriveIdentity("gorocks-2", "gorocks", 3, 7000)
		if err != nil {
			t.Fatalf("deriveIdentity for ordinal 2 returned error: %v", err)
		}
		if a.Peers != b.Peers {
			t.Fatalf("Peers differ across ordinals of the same cluster: %q vs %q", a.Peers, b.Peers)
		}
	})

	t.Run("invalid pod name", func(t *testing.T) {
		cases := []string{"gorocks", "gorocks-abc", "gorocks-", "-1", ""}
		for _, podName := range cases {
			if _, err := deriveIdentity(podName, "gorocks", 3, 7000); err == nil {
				t.Errorf("deriveIdentity(%q, ...) = nil error, want error", podName)
			}
		}
	})

	t.Run("ordinal out of range", func(t *testing.T) {
		if _, err := deriveIdentity("gorocks-5", "gorocks", 3, 7000); err == nil {
			t.Errorf("deriveIdentity(%q, replicas=3) = nil error, want error for out-of-range ordinal", "gorocks-5")
		}
		if _, err := deriveIdentity("gorocks-3", "gorocks", 3, 7000); err == nil {
			t.Errorf("deriveIdentity(%q, replicas=3) = nil error, want error for ordinal == replicas", "gorocks-3")
		}
	})

	t.Run("invalid config", func(t *testing.T) {
		if _, err := deriveIdentity("gorocks-0", "gorocks", 0, 7000); err == nil {
			t.Errorf("deriveIdentity with replicas=0 = nil error, want error")
		}
		if _, err := deriveIdentity("gorocks-0", "gorocks", -1, 7000); err == nil {
			t.Errorf("deriveIdentity with replicas=-1 = nil error, want error")
		}
		if _, err := deriveIdentity("gorocks-0", "", 3, 7000); err == nil {
			t.Errorf("deriveIdentity with empty serviceName = nil error, want error")
		}
		if _, err := deriveIdentity("gorocks-0", "gorocks", 3, 0); err == nil {
			t.Errorf("deriveIdentity with port=0 = nil error, want error")
		}
		if _, err := deriveIdentity("gorocks-0", "gorocks", 3, -1); err == nil {
			t.Errorf("deriveIdentity with port=-1 = nil error, want error")
		}
	})
}
