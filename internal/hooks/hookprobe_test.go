package hooks

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"
)

// runHookprobe is the program that hook tests run as a hook command. The test
// binary runs it instead of its tests when TestMain sees hookprobeEnv.
func runHookprobe() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: hookprobe SUBCOMMAND [ARGS...]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "stdin":
		if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case "env":
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: hookprobe env KEY")
			os.Exit(2)
		}
		fmt.Println(os.Getenv(os.Args[2]))
	case "both":
		if len(os.Args) != 4 {
			fmt.Fprintln(os.Stderr, "usage: hookprobe both OUT_LINE ERR_LINE")
			os.Exit(2)
		}
		// Test helper: writing the literal arg to each stream is the whole
		// point of this subcommand; gosec G705 (taint analysis) is moot
		// here because the binary is built only by tests in this repo and
		// is never exposed to untrusted callers.
		_, _ = fmt.Fprintln(os.Stdout, os.Args[2]) //nolint:gosec // G705: test helper, see comment
		_, _ = fmt.Fprintln(os.Stderr, os.Args[3]) //nolint:gosec // G705: test helper, see comment
	case "exit":
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: hookprobe exit N")
			os.Exit(2)
		}
		n, err := strconv.Atoi(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		os.Exit(n)
	case "sleep":
		if len(os.Args) != 3 && len(os.Args) != 4 {
			fmt.Fprintln(os.Stderr, "usage: hookprobe sleep DURATION [READY_ADDR]")
			os.Exit(2)
		}
		d, err := time.ParseDuration(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		if len(os.Args) == 4 {
			conn := reportReady(os.Args[3])
			defer func() { _ = conn.Close() }()
		}
		stayAlive(d)
	case "term-delay":
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "usage: hookprobe term-delay DURATION")
			os.Exit(2)
		}
		d, err := time.ParseDuration(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM)
		<-ch
		stayAlive(d)
	case "term-ignore":
		signal.Ignore(syscall.SIGTERM)
		var readyAddr string
		if len(os.Args) >= 4 {
			readyAddr = os.Args[3]
		}
		if readyAddr != "" {
			conn := reportReady(readyAddr)
			defer func() { _ = conn.Close() }()
		}
		if len(os.Args) >= 3 {
			d, err := time.ParseDuration(os.Args[2])
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			stayAlive(d)
			return
		}
		// No-arg fallback: stay alive until SIGKILL. A bare select{}
		// can trip Go's deadlock detector ("all goroutines are asleep -
		// deadlock"); a timer-backed loop keeps the runtime busy.
		for {
			stayAlive(time.Hour)
		}
	case "spawn-orphan":
		if len(os.Args) != 3 && len(os.Args) != 4 {
			fmt.Fprintln(os.Stderr, "usage: hookprobe spawn-orphan DURATION [READY_ADDR]")
			os.Exit(2)
		}
		d, err := time.ParseDuration(os.Args[2])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		var readyAddr string
		if len(os.Args) == 4 {
			readyAddr = os.Args[3]
		}
		spawnOrphanAndExit(d, readyAddr)
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand: %q\n", os.Args[1]) //nolint:gosec // G705: diagnostic echo in test helper
		os.Exit(2)
	}
}

// reportReady sends this process's PID to the test listening on addr. The
// connection stays open for as long as the process lives.
func reportReady(addr string) net.Conn {
	conn, err := new(net.Dialer).DialContext(context.Background(), "tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if _, err := fmt.Fprintf(conn, "%d\n", os.Getpid()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return conn
}

// stayAlive keeps this process running for d, unless its runner kills it first.
func stayAlive(d time.Duration) {
	time.Sleep(d) //nolint:kennlint // sleeptest: this is the hook process, not a test; how long it runs is the test input
}
