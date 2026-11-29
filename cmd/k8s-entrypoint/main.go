// Command k8s-entrypoint derives this pod's --raft-node-id/--raft-bind/
// --raft-peers from its own StatefulSet pod name and a shared replica count,
// then execs the real gorocks server binary with those flags appended.
//
// It exists so that deploy/k8s/statefulset.yaml never has to hand-maintain
// a per-pod peer list: every pod runs the identical container spec, and this
// binary turns $(hostname) plus a handful of env vars into the flags that
// GOROCKS-2's clustering support needs.
package main

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "k8s-entrypoint: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	podName := os.Getenv("POD_NAME")
	if podName == "" {
		return fmt.Errorf("POD_NAME must be set (e.g. via fieldRef: metadata.name)")
	}

	serviceName := os.Getenv("RAFT_SERVICE_NAME")
	if serviceName == "" {
		return fmt.Errorf("RAFT_SERVICE_NAME must be set to the headless Service's name")
	}

	replicasStr := os.Getenv("RAFT_REPLICAS")
	replicas, err := strconv.Atoi(replicasStr)
	if err != nil {
		return fmt.Errorf("RAFT_REPLICAS must be a positive integer, got %q: %w", replicasStr, err)
	}

	portStr := os.Getenv("RAFT_PORT")
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return fmt.Errorf("RAFT_PORT must be a positive integer, got %q: %w", portStr, err)
	}

	bootstrap := os.Getenv("RAFT_BOOTSTRAP")
	if bootstrap != "true" && bootstrap != "false" {
		return fmt.Errorf("RAFT_BOOTSTRAP must be exactly \"true\" or \"false\", got %q", bootstrap)
	}

	serverBin := os.Getenv("RAFT_SERVER_BIN")
	if serverBin == "" {
		return fmt.Errorf("RAFT_SERVER_BIN must be set to the path of the real server binary")
	}

	id, err := deriveIdentity(podName, serviceName, replicas, port)
	if err != nil {
		return fmt.Errorf("deriving Raft identity: %w", err)
	}

	args := append([]string{
		serverBin,
		"-raft-node-id=" + id.NodeID,
		"-raft-bind=" + id.BindAddr,
		"-raft-peers=" + id.Peers,
		"-raft-bootstrap=" + bootstrap,
	}, os.Args[1:]...)

	if err := syscall.Exec(serverBin, args, os.Environ()); err != nil {
		return fmt.Errorf("exec %s: %w", serverBin, err)
	}
	return nil
}
