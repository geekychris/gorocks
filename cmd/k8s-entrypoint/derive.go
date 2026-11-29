package main

import (
	"fmt"
	"strconv"
	"strings"
)

// Identity holds the --raft-node-id/--raft-bind/--raft-peers values a pod
// should start the real server with, derived purely from its own stable
// name and the cluster's known replica count.
type Identity struct {
	NodeID   string
	BindAddr string
	Peers    string
}

// deriveIdentity computes podName's Raft identity within a StatefulSet-backed
// cluster of replicas pods fronted by serviceName, all listening for Raft
// traffic on port. podName must be a StatefulSet pod name of the form
// "<prefix>-<ordinal>" (e.g. "gorocks-1"), with ordinal in [0, replicas).
//
// Peers is identical across every ordinal of the same (prefix, serviceName,
// replicas, port) so that every pod in the cluster can start with the exact
// same --raft-peers value -- no per-pod peer list needs to be maintained by
// hand.
func deriveIdentity(podName, serviceName string, replicas, port int) (Identity, error) {
	if replicas <= 0 {
		return Identity{}, fmt.Errorf("replicas must be positive, got %d", replicas)
	}
	if serviceName == "" {
		return Identity{}, fmt.Errorf("serviceName must not be empty")
	}
	if port <= 0 {
		return Identity{}, fmt.Errorf("port must be positive, got %d", port)
	}

	prefix, ordinal, err := splitPodName(podName)
	if err != nil {
		return Identity{}, err
	}
	if ordinal < 0 || ordinal >= replicas {
		return Identity{}, fmt.Errorf("pod ordinal %d is out of range for %d replicas", ordinal, replicas)
	}

	peerParts := make([]string, replicas)
	for i := 0; i < replicas; i++ {
		peerName := fmt.Sprintf("%s-%d", prefix, i)
		peerParts[i] = fmt.Sprintf("%s=%s.%s:%d", peerName, peerName, serviceName, port)
	}

	return Identity{
		NodeID:   podName,
		BindAddr: fmt.Sprintf("%s.%s:%d", podName, serviceName, port),
		Peers:    strings.Join(peerParts, ","),
	}, nil
}

// splitPodName splits a StatefulSet pod name of the form "<prefix>-<ordinal>"
// into its prefix and ordinal.
func splitPodName(podName string) (prefix string, ordinal int, err error) {
	idx := strings.LastIndex(podName, "-")
	if idx <= 0 || idx == len(podName)-1 {
		return "", 0, fmt.Errorf("invalid StatefulSet pod name %q: want <prefix>-<ordinal>", podName)
	}

	prefix = podName[:idx]
	ordinal, convErr := strconv.Atoi(podName[idx+1:])
	if convErr != nil {
		return "", 0, fmt.Errorf("invalid StatefulSet pod name %q: ordinal suffix is not numeric: %w", podName, convErr)
	}

	return prefix, ordinal, nil
}
