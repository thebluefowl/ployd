// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 The Ployd Authors

package sqliteguard

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"
)

// Main is `ployd-operator sqlite-guard <install|run|sleep|exec> ...`; args
// are what follows sqlite-guard. It returns the process's exit code.
func Main(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: sqlite-guard install DST | run ... -- CMD | sleep SECONDS | exec ... -- CMD")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	var code int
	var err error
	switch args[0] {
	case "install":
		if len(args) != 2 {
			return 2
		}
		err = install(args[1])
	case "sleep":
		// The sidecar's preStop: the app is gone, wait for the last sync.
		var secs int
		if len(args) == 2 {
			secs, _ = strconv.Atoi(args[1])
		}
		time.Sleep(time.Duration(secs) * time.Second)
	case "run":
		err = run(ctx, args[1:])
	case "exec":
		code, err = execMain(ctx, args[1:])
	default:
		err = fmt.Errorf("unknown command %q", args[0])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sqlite-guard:", err)
		if code == 0 {
			code = 1
		}
	}
	return code
}

// install copies this binary to dst, for the Litestream image to run.
func install(dst string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	in, err := os.Open(self) //nolint:gosec // our own binary
	if err != nil {
		return err
	}
	defer in.Close()                                                        //nolint:errcheck // read-only
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755) //nolint:gosec // 0755: it is executed
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// split cuts args at "--": flags, then the command.
func split(args []string) (flags, cmd []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

func run(ctx context.Context, args []string) error {
	flags, cmd := split(args)
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	lease := fs.String("lease", "", "Lease name")
	db := fs.String("db", "", "database file (its size goes on the Lease)")
	addr := fs.String("addr", ":9101", "listener of /leader")
	secs := fs.Int("lease-seconds", 15, "Lease duration")
	if err := fs.Parse(flags); err != nil {
		return err
	}
	if *lease == "" || len(cmd) == 0 {
		return errors.New("run needs --lease and a command after --")
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	dur := time.Duration(*secs) * time.Second
	g := &Guard{Leases: cs.CoordinationV1().Leases(os.Getenv("POD_NAMESPACE")), Name: *lease,
		Holder: os.Getenv("POD_NAME") + "/" + os.Getenv("POD_UID"), Duration: dur, RenewDeadline: dur * 2 / 3,
		Interval: dur / 5, Size: func() int64 {
			if st, err := os.Stat(*db); err == nil {
				return st.Size()
			}
			return 0
		}}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { _ = g.Serve(ctx, *addr) }()
	return g.Run(ctx, Command(cmd))
}

// execMain runs a command in the app container of the live pod and returns
// its exit code: a command job's whole run.
func execMain(ctx context.Context, args []string) (int, error) {
	flags, cmd := split(args)
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	pod := fs.String("pod", "", "pod")
	container := fs.String("container", "", "container")
	if err := fs.Parse(flags); err != nil {
		return 0, err
	}
	if *pod == "" || len(cmd) == 0 {
		return 0, errors.New("exec needs --pod and a command after --")
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return 0, err
	}
	ns, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return 0, err
	}
	return Exec(ctx, cfg, string(ns), *pod, *container, cmd, os.Stdout, os.Stderr)
}

// Exec runs cmd in a container of a pod and returns its exit code.
func Exec(ctx context.Context, cfg *rest.Config, ns, pod, container string, cmd []string, out, errOut io.Writer) (int, error) {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return 0, err
	}
	req := cs.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns).Name(pod).SubResource("exec").
		VersionedParams(execOptions(container, cmd), parameterCodec)
	ex, err := remotecommand.NewSPDYExecutor(cfg, "POST", req.URL())
	if err != nil {
		return 0, err
	}
	err = ex.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: out, Stderr: errOut})
	var ee utilexec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitStatus(), nil
	}
	return 0, err
}
