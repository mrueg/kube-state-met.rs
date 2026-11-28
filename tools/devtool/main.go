// Command devtool holds the development tools that run Go and Rust
// kube-state-metrics side by side, and the recorders of Go behaviour:
//
//	devtool compare [flags] [extra ksm flags]   scrapes Go and Rust against the fake API server (ADR-003)
//	devtool live --kubeconfig PATH [flags]      the same against a live cluster (read-only)
//	devtool timeouts                            compares the --server-*-timeout behaviour
//	devtool cli-cases GO_BINARY HARNESS OUT_DIR records the Go command line as test tables
//	devtool golden-fixtures                     turns the store goldens into fake-apiserver fixtures
//
// Build it with `go build -C tools/devtool -o ../../target/devtool .`; it
// finds the repository from the working directory, so it runs from anywhere
// inside it.
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const usage = `usage: devtool <command> [args]

commands:
  compare [--rust PATH] [--go PATH] [--fixtures DIR] [--resources LIST] [--wait SECONDS]
          [--path PATH]... [--telemetry-prefix PREFIX]... [extra ksm flags]
      Scrapes Go and Rust side by side against the fake API server and compares
      by ADR-003.
  live --kubeconfig PATH [--rounds 3] [--rust PATH] [--go PATH] [extra ksm flags]
      Smoke test against a live cluster (read-only: list and watch only).
  timeouts
      Compares Go and Rust server timeouts (--server-*-timeout).
  cli-cases GO_BINARY HARNESS OUT_DIR
      Records the Go command line behaviour as test tables (tools/golden-go/options/run.sh).
  golden-fixtures
      Turns testdata/golden/stores.jsonl into testdata/fixtures/golden/objects.json.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var code int
	switch cmd {
	case "compare":
		code = runCompare(args)
	case "live":
		code = runLive(args)
	case "timeouts":
		code = runTimeouts()
	case "cli-cases":
		code = runCLICases(args)
	case "golden-fixtures":
		code = runGoldenFixtures()
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		code = 2
	}
	os.Exit(code)
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "devtool: "+format+"\n", a...)
	os.Exit(1)
}

// root is the repository root: the nearest directory above the working
// directory that holds tools/devtool.
var root = func() string {
	wd, err := os.Getwd()
	if err != nil {
		fatal("%v", err)
	}
	for d := wd; ; d = filepath.Dir(d) {
		if st, err := os.Stat(filepath.Join(d, "tools", "devtool")); err == nil && st.IsDir() {
			return d
		}
		if filepath.Dir(d) == d {
			return wd
		}
	}
}()

func inRoot(p string) string { return filepath.Join(root, p) }

// knownFlags splits args into the flags in spec (name -> repeatable) and the
// rest, which go to kube-state-metrics; both --name=value and --name value.
func knownFlags(args []string, spec map[string]bool) (map[string][]string, []string) {
	got, extra := map[string][]string{}, []string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "--") {
			extra = append(extra, a)
			continue
		}
		if _, ok := spec[name]; !ok {
			extra = append(extra, a)
			continue
		}
		if !hasVal {
			if i+1 >= len(args) {
				fatal("--%s needs a value", name)
			}
			i++
			val = args[i]
		}
		if spec[name] {
			got[name] = append(got[name], val)
		} else {
			got[name] = []string{val}
		}
	}
	return got, extra
}

func flagOr(got map[string][]string, name, def string) string {
	if v, ok := got[name]; ok {
		return v[len(v)-1]
	}
	return def
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fatal("%v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitPort(port int, deadline time.Time) bool {
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
			c.Close()
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// procs are started processes, stopped together.
type procs []*exec.Cmd

func (ps *procs) start(logf *os.File, env []string, name string, args ...string) {
	c := exec.Command(name, args...)
	c.Stdout, c.Stderr, c.Env = logf, logf, env
	if err := c.Start(); err != nil {
		fatal("%s: %v", name, err)
	}
	*ps = append(*ps, c)
}

func (ps procs) stop() {
	for _, c := range ps {
		c.Process.Signal(syscall.SIGTERM)
	}
	for _, c := range ps {
		done := make(chan struct{})
		go func() { c.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			c.Process.Kill()
		}
	}
}

// startFake starts the fake API server on fixtures and waits for its kubeconfig.
func startFake(ps *procs, logf *os.File, fixtures, kubeconfig string) {
	ps.start(logf, nil, inRoot("target/debug/fake-apiserver"), "--listen", fmt.Sprintf("127.0.0.1:%d", freePort()),
		"--fixtures", fixtures, "--kubeconfig-out", kubeconfig)
	for deadline := time.Now().Add(120 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(kubeconfig); err == nil {
			return
		}
		if time.Now().After(deadline) {
			ps.stop()
			fatal("the fake API server wrote no kubeconfig (log: %s)", logf.Name())
		}
	}
}

// ksmArgs are the flags every kube-state-metrics run gets.
func ksmArgs(kubeconfig string, port, telemetryPort int) []string {
	return []string{"--kubeconfig", kubeconfig, "--port", fmt.Sprint(port), "--telemetry-port", fmt.Sprint(telemetryPort),
		"--host", "127.0.0.1", "--telemetry-host", "127.0.0.1"}
}

// response is one HTTP answer; non-2xx answers are responses too.
type response struct {
	status int
	header http.Header
	body   string
}

var client = &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{DisableCompression: true}}

func get(port int, path string, header map[string]string) response {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	if err != nil {
		fatal("%v", err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		fatal("GET %s: %v", req.URL, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		fatal("GET %s: %v", req.URL, err)
	}
	return response{resp.StatusCode, resp.Header, string(b)}
}

func tempDir() string {
	d, err := os.MkdirTemp("", "devtool-")
	if err != nil {
		fatal("%v", err)
	}
	return d
}

func createLog(dir string) *os.File {
	f, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		fatal("%v", err)
	}
	return f
}
