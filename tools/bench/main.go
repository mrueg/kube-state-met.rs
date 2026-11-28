// Command bench is the end-to-end benchmark: kube-state-metrics in Go vs
// kube-state-met.rs (ADR-008).
//
// Both binaries run against the same fake API server serving a generated
// cluster. For every scale and implementation it measures:
//   - sync time: start until /metrics reports every pod (kube_pod_info lines)
//   - scrape latency p50 / p90 / p99 and response size (N scrapes, text format)
//   - gzip scrape latency p50 / p90 / p99
//   - CPU seconds per scrape (plain and gzip), from the process' own CPU time
//   - throughput: -concurrency clients scrape back to back for -load-seconds
//     (plain, then gzip); scrapes/s, MB/s, latency p50 / p99 under load, CPU
//     cores used and peak RSS
//   - RSS after sync, peak RSS (VmHWM), CPU seconds used (start..end)
//
// With -churn RATE, a second fake API server sends RATE pod MODIFIED events
// per second to the open watches; after sync it measures the CPU (cores) and
// RSS each binary needs to keep up, over -churn-seconds without scrapes.
//
// Every scrape opens a new connection and times the whole body (gzip: the
// compressed body, not decompressed).
//
// Against a real cluster (tools/kind-kwok-bench/run.sh): -kubeconfig PATH
// -pods N measures the cluster as it is (N: the pods it holds); no fake
// server, no churn run.
//
// With -rounds N, every measurement runs N times, alternating which binary
// goes first (go, rust, then rust, go, ...), so drift on a shared machine hits
// both alike. The report gives the median of every column; each ratio is taken
// per round (Go and Rust measured back to back) and reported as the median
// with its min-max range.
//
// -json PATH also writes the raw samples; -merge A.json B.json ... writes one
// report from the samples of several runs (CI runs the benchmark on several
// runners and merges them, so the numbers cover a spread of machines).
//
// Usage:
//
//	bench [-scales 1000,10000,50000] [-scrapes 30] [-rounds 1] [-churn 1000] [-churn-seconds 20]
//	      [-out bench/RESULTS.md] [-json PATH] [-micro target/criterion-summary.txt]
//	      [-go PATH] [-rust PATH] [-fake PATH]
//	bench [-out PATH] [-micro PATH] -merge A.json B.json ...
//
// Run from the repository root. Build first: cargo build --release -p
// kube-state-metrics -p fake-apiserver, and the Go binary (bench/run.sh does
// all of it).
package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Load is one throughput run.
type Load struct {
	RPS          float64 `json:"rps"`
	MBPS         float64 `json:"mbps"`
	P50          float64 `json:"p50_ms"`
	P99          float64 `json:"p99_ms"`
	Cores        float64 `json:"cores"`
	CPUPerScrape float64 `json:"cpu_per_scrape_ms"`
	N            int     `json:"n"`
}

// Result is one implementation measured once at one scale.
type Result struct {
	Impl       string  `json:"impl"`
	Pods       int     `json:"pods"`
	Spec       string  `json:"spec"`
	Round      int     `json:"round"`
	Run        int     `json:"run"`
	SyncS      float64 `json:"sync_s"`
	P50        float64 `json:"p50_ms"`
	P90        float64 `json:"p90_ms"`
	P99        float64 `json:"p99_ms"`
	GzP50      float64 `json:"gzip_p50_ms"`
	GzP90      float64 `json:"gzip_p90_ms"`
	GzP99      float64 `json:"gzip_p99_ms"`
	CPUScrape  float64 `json:"cpu_scrape_ms"`
	CPUGz      float64 `json:"cpu_gz_scrape_ms"`
	RSSSeqPeak float64 `json:"rss_seq_peak_mb"`
	Load       *Load   `json:"load"`
	LoadGz     *Load   `json:"load_gz"`
	Bytes      int64   `json:"bytes"`
	GzBytes    int64   `json:"gz_bytes"`
	RSSSync    float64 `json:"rss_sync_mb"`
	RSSPeak    float64 `json:"rss_peak_mb"`
	RSSEnd     float64 `json:"rss_end_mb"`
	CPUS       float64 `json:"cpu_s"`
}

// Churn is one implementation under watch-event load.
type Churn struct {
	Impl    string  `json:"impl"`
	Pods    int     `json:"pods"`
	Rate    int     `json:"rate"`
	Round   int     `json:"round"`
	Run     int     `json:"run"`
	Cores   float64 `json:"cores"`
	RSS     float64 `json:"rss_mb"`
	RSSPeak float64 `json:"rss_peak_mb"`
}

// Samples is everything one invocation measured, as written by -json.
type Samples struct {
	CPU          string   `json:"cpu"`
	CPUs         int      `json:"cpus"`
	System       string   `json:"system"`
	Date         string   `json:"date"`
	Scrapes      int      `json:"scrapes"`
	Rounds       int      `json:"rounds"`
	Source       string   `json:"source"`
	Clients      int      `json:"clients"`
	LoadSeconds  int      `json:"load_seconds"`
	ChurnSeconds int      `json:"churn_seconds"`
	Results      []Result `json:"results"`
	Churn        []Churn  `json:"churn"`
}

const mib = 1 << 20

// clockTicks is USER_HZ, the unit of /proc/<pid>/stat CPU times (100 on Linux).
const clockTicks = 100

var client = &http.Client{
	Timeout:   120 * time.Second,
	Transport: &http.Transport{DisableKeepAlives: true, DisableCompression: true},
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// procStatus returns a /proc/<pid>/status field in bytes (fields in kB).
func procStatus(pid int, key string) float64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0
	}
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(line, key+":"); ok {
			f := strings.Fields(v)
			if len(f) > 0 {
				n, _ := strconv.ParseFloat(f[0], 64)
				return n * 1024
			}
		}
	}
	return 0
}

func procMB(pid int, key string) float64 { return procStatus(pid, key) / mib }

// cpuSeconds is the user plus system CPU time of a process.
func cpuSeconds(pid int) float64 {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(b)
	f := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
	if len(f) < 13 {
		return 0
	}
	u, _ := strconv.ParseFloat(f[11], 64)
	k, _ := strconv.ParseFloat(f[12], 64)
	return (u + k) / clockTicks
}

// scrape fetches /metrics once on a new connection. It returns the seconds
// until the whole body was read, its size, and the body when keep is set.
func scrape(port int, gzip, keep bool) (float64, int64, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/metrics", port), nil)
	if err != nil {
		return 0, 0, nil, err
	}
	if gzip {
		req.Header.Set("Accept-Encoding", "gzip")
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, nil, fmt.Errorf("scrape: %s", resp.Status)
	}
	if keep {
		body, err := io.ReadAll(resp.Body)
		return time.Since(start).Seconds(), int64(len(body)), body, err
	}
	n, err := io.Copy(io.Discard, resp.Body)
	return time.Since(start).Seconds(), n, nil, err
}

func waitPort(port int, deadline time.Time) bool {
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			c.Close()
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

// pct is the nearest-rank percentile (index rounded half to even).
func pct(xs []float64, p float64) float64 {
	s := slices.Clone(xs)
	slices.Sort(s)
	i := int(math.RoundToEven(p / 100 * float64(len(s)-1)))
	return s[min(len(s)-1, i)]
}

func median(xs []float64) float64 {
	s := slices.Clone(xs)
	slices.Sort(s)
	n := len(s)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// load runs `clients` goroutines scraping back to back for `seconds`.
func load(port int, gzip bool, clients, seconds, pid int) (*Load, error) {
	var (
		mu       sync.Mutex
		times    []float64
		total    int64
		firstErr error
		wg       sync.WaitGroup
	)
	stop := time.Now().Add(time.Duration(seconds) * time.Second)
	c0, t0 := cpuSeconds(pid), time.Now()
	for range clients {
		wg.Go(func() {
			for time.Now().Before(stop) {
				t, n, _, err := scrape(port, gzip, false)
				mu.Lock()
				if err != nil {
					firstErr = cmp.Or(firstErr, err)
					mu.Unlock()
					return
				}
				times = append(times, t)
				total += n
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	wall := time.Since(t0).Seconds()
	cpu := cpuSeconds(pid) - c0
	return &Load{
		RPS: float64(len(times)) / wall, MBPS: float64(total) / wall / mib,
		P50: pct(times, 50) * 1e3, P99: pct(times, 99) * 1e3,
		Cores: cpu / wall, CPUPerScrape: cpu / float64(len(times)) * 1e3, N: len(times),
	}, nil
}

// proc is a started kube-state-metrics binary.
type proc struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func start(binary string, logf *os.File, args ...string) (*proc, error) {
	cmd := exec.Command(binary, args...)
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &proc{cmd: cmd, done: make(chan struct{})}
	go func() { cmd.Wait(); close(p.done) }()
	return p, nil
}

func (p *proc) pid() int { return p.cmd.Process.Pid }

func (p *proc) stop() {
	p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
		p.cmd.Process.Kill()
		<-p.done
	}
}

// startKSM starts a binary against kubeconfig and waits until it lists every pod.
func startKSM(binary, kubeconfig string, pods int, logf *os.File, gzip bool) (*proc, int, float64, error) {
	port, tport := freePort(), freePort()
	args := []string{"--kubeconfig", kubeconfig, "--port", strconv.Itoa(port), "--telemetry-port", strconv.Itoa(tport),
		"--host", "127.0.0.1", "--telemetry-host", "127.0.0.1"}
	if gzip {
		args = append(args, "--enable-gzip-encoding")
	}
	t0 := time.Now()
	p, err := start(binary, logf, args...)
	if err != nil {
		return nil, 0, 0, err
	}
	if !waitPort(port, t0.Add(60*time.Second)) {
		p.stop()
		return nil, 0, 0, fmt.Errorf("%s did not listen", binary)
	}
	for time.Since(t0) < 600*time.Second {
		if _, _, body, err := scrape(port, false, true); err == nil && bytes.Count(body, []byte("\nkube_pod_info{")) >= pods {
			return p, port, time.Since(t0).Seconds(), nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	p.stop()
	return nil, 0, 0, fmt.Errorf("%s did not sync %d pods", binary, pods)
}

// scrapes runs n sequential scrapes; it returns their times, the last size and the CPU per scrape.
func scrapes(port, pid, n int, gzip bool) ([]float64, int64, float64, error) {
	var (
		times []float64
		size  int64
	)
	c0 := cpuSeconds(pid)
	for range n {
		t, s, _, err := scrape(port, gzip, false)
		if err != nil {
			return nil, 0, 0, err
		}
		times = append(times, t)
		size = s
	}
	return times, size, (cpuSeconds(pid) - c0) / float64(n), nil
}

func runOne(binary, kubeconfig string, pods, n int, logf *os.File, clients, loadSeconds int) (r Result, err error) {
	p, port, sync, err := startKSM(binary, kubeconfig, pods, logf, true)
	if err != nil {
		return r, err
	}
	defer p.stop()
	pid := p.pid()
	r.SyncS = sync
	r.RSSSync = procMB(pid, "VmRSS")
	times, size, cpuPlain, err := scrapes(port, pid, n, false)
	if err != nil {
		return r, err
	}
	gz, gzSize, cpuGz, err := scrapes(port, pid, n, true)
	if err != nil {
		return r, err
	}
	r.RSSSeqPeak = procMB(pid, "VmHWM")
	if loadSeconds > 0 {
		if r.Load, err = load(port, false, clients, loadSeconds, pid); err != nil {
			return r, err
		}
		if r.LoadGz, err = load(port, true, clients, loadSeconds, pid); err != nil {
			return r, err
		}
	}
	if gzSize >= size {
		return r, fmt.Errorf("%s: gzip scrape was not compressed", binary)
	}
	r.P50, r.P90, r.P99 = pct(times, 50)*1e3, pct(times, 90)*1e3, pct(times, 99)*1e3
	r.GzP50, r.GzP90, r.GzP99 = pct(gz, 50)*1e3, pct(gz, 90)*1e3, pct(gz, 99)*1e3
	r.CPUScrape, r.CPUGz = cpuPlain*1e3, cpuGz*1e3
	r.Bytes, r.GzBytes = size, gzSize
	r.RSSPeak, r.RSSEnd, r.CPUS = procMB(pid, "VmHWM"), procMB(pid, "VmRSS"), cpuSeconds(pid)
	return r, nil
}

func runChurn(binary, kubeconfig string, pods, seconds int, logf *os.File) (c Churn, err error) {
	p, _, _, err := startKSM(binary, kubeconfig, pods, logf, false)
	if err != nil {
		return c, err
	}
	defer p.stop()
	time.Sleep(3 * time.Second) // settle after the sync scrapes
	c0, t0 := cpuSeconds(p.pid()), time.Now()
	time.Sleep(time.Duration(seconds) * time.Second)
	c.Cores = (cpuSeconds(p.pid()) - c0) / time.Since(t0).Seconds()
	c.RSS, c.RSSPeak = procMB(p.pid(), "VmRSS"), procMB(p.pid(), "VmHWM")
	return c, nil
}

func startFake(fake, spec, kubeconfig string, logf *os.File, extra ...string) (*proc, error) {
	args := append([]string{"--listen", fmt.Sprintf("127.0.0.1:%d", freePort()), "--generate", spec,
		"--kubeconfig-out", kubeconfig}, extra...)
	p, err := start(fake, logf, args...)
	if err != nil {
		return nil, err
	}
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(kubeconfig); err == nil {
			return p, nil
		}
	}
	p.stop()
	return nil, errors.New("the fake API server wrote no kubeconfig")
}

func cpuModel() string {
	b, err := os.ReadFile("/proc/cpuinfo")
	if err == nil {
		for line := range strings.Lines(string(b)) {
			if strings.HasPrefix(line, "model name") {
				_, v, _ := strings.Cut(line, ":")
				return strings.TrimSpace(v)
			}
		}
	}
	return "unknown"
}

func main() {
	log.SetFlags(0)
	var (
		scales       = flag.String("scales", "1000,10000,50000", "pod counts to generate")
		nScrapes     = flag.Int("scrapes", 30, "sequential scrapes per measurement")
		rounds       = flag.Int("rounds", 1, "measure every scale this often, alternating the order")
		goBin        = flag.String("go", "target/ksm-go/kube-state-metrics", "the Go binary")
		rustBin      = flag.String("rust", "target/release/kube-state-metrics", "the Rust binary")
		fakeBin      = flag.String("fake", "target/release/fake-apiserver", "the fake API server")
		out          = flag.String("out", "bench/RESULTS.md", "the report")
		jsonOut      = flag.String("json", "", "also write the raw samples to this file")
		merge        = flag.Bool("merge", false, "write one report from the -json files given as arguments; measure nothing")
		micro        = flag.String("micro", "", "criterion output to append to the report")
		churnRate    = flag.Int("churn", 1000, "pod events per second for the churn run (0: skip)")
		churnSeconds = flag.Int("churn-seconds", 20, "length of the churn measurement")
		clients      = flag.Int("concurrency", 4, "clients in the throughput run")
		loadSeconds  = flag.Int("load-seconds", 15, "length of each throughput run (0: skip)")
		kubeconfig   = flag.String("kubeconfig", "", "benchmark against this cluster instead of the fake API server")
		clusterPods  = flag.Int("pods", 0, "with -kubeconfig: the pods in the cluster (sync is reached when all are listed)")
		source       = flag.String("source", "the same fake API server (tools/fake-apiserver, generated cluster: pods plus "+
			"deployments, replicasets, services, configmaps, secrets, jobs, namespaces and nodes in proportion)",
			"what the binaries ran against, for the report")
	)
	flag.Parse()
	if *merge {
		if flag.NArg() == 0 {
			log.Fatal("-merge needs the -json files as arguments")
		}
		var runs []Samples
		for i, path := range flag.Args() {
			b, err := os.ReadFile(path)
			if err != nil {
				log.Fatal(err)
			}
			var s Samples
			if err := json.Unmarshal(b, &s); err != nil {
				log.Fatalf("%s: %v", path, err)
			}
			for j := range s.Results {
				s.Results[j].Run = i
			}
			for j := range s.Churn {
				s.Churn[j].Run = i
			}
			runs = append(runs, s)
		}
		writeReport(*out, runs, *micro)
		return
	}

	tmp, err := os.MkdirTemp("", "ksm-bench-")
	if err != nil {
		log.Fatal(err)
	}
	logPath := filepath.Join(tmp, "bench.log")
	logf, err := os.Create(logPath)
	if err != nil {
		log.Fatal(err)
	}
	run := Samples{CPU: cpuModel(), CPUs: runtime.NumCPU(), System: "Linux " + kernelArch(),
		Date: time.Now().Format("2006-01-02"), Scrapes: *nScrapes, Rounds: *rounds, Source: *source,
		Clients: *clients, LoadSeconds: *loadSeconds, ChurnSeconds: *churnSeconds}

	type impl struct{ name, binary string }
	order := func(round int) []impl {
		o := []impl{{"go", *goBin}, {"rust", *rustBin}}
		if round%2 == 1 {
			slices.Reverse(o)
		}
		return o
	}
	measure := func(kc string, pods int, spec string, round int) {
		for _, im := range order(round) {
			r, err := runOne(im.binary, kc, pods, *nScrapes, logf, *clients, *loadSeconds)
			if err != nil {
				log.Fatalf("%s: %v (log: %s)", im.name, err, logPath)
			}
			r.Impl, r.Pods, r.Spec, r.Round = im.name, pods, spec, round
			run.Results = append(run.Results, r)
			fmt.Printf("%6d pods %4s #%d: sync %.2fs  p50 %.1fms  p99 %.1fms  gzip %.1fms  rss %.0fMB (peak %.0f)  cpu %.1fs\n",
				pods, im.name, round+1, r.SyncS, r.P50, r.P99, r.GzP50, r.RSSEnd, r.RSSPeak, r.CPUS)
			for _, l := range []struct {
				k string
				l *Load
			}{{"load", r.Load}, {"load_gz", r.LoadGz}} {
				if l.l != nil {
					fmt.Printf("%20s%s: %.1f scrapes/s  %.0f MB/s  p50 %.0fms  p99 %.0fms  %.2f cores\n",
						"", l.k, l.l.RPS, l.l.MBPS, l.l.P50, l.l.P99, l.l.Cores)
				}
			}
		}
	}

	if *kubeconfig != "" {
		if *clusterPods == 0 {
			log.Fatal("-kubeconfig needs -pods")
		}
		for round := range *rounds {
			measure(*kubeconfig, *clusterPods, "cluster", round)
		}
	} else {
		for s := range strings.SplitSeq(*scales, ",") {
			pods, err := strconv.Atoi(s)
			if err != nil {
				log.Fatalf("-scales: %v", err)
			}
			spec := fmt.Sprintf("pods=%d,deployments=%d,replicasets=%d,services=%d,configmaps=%d,secrets=%d,jobs=%d",
				pods, pods/10, pods/5, pods/20, pods/10, pods/10, pods/50)
			kc := filepath.Join(tmp, fmt.Sprintf("kubeconfig-%d", pods))
			fake, err := startFake(*fakeBin, spec, kc, logf)
			if err != nil {
				log.Fatal(err)
			}
			for round := range *rounds {
				measure(kc, pods, spec, round)
			}
			fake.stop()
			if *churnRate <= 0 {
				continue
			}
			kc = filepath.Join(tmp, fmt.Sprintf("kubeconfig-churn-%d", pods))
			fake, err = startFake(*fakeBin, spec, kc, logf, "--churn", strconv.Itoa(*churnRate))
			if err != nil {
				log.Fatal(err)
			}
			for round := range *rounds {
				for _, im := range order(round) {
					c, err := runChurn(im.binary, kc, pods, *churnSeconds, logf)
					if err != nil {
						log.Fatalf("%s: %v (log: %s)", im.name, err, logPath)
					}
					logf.Sync()
					if b, _ := os.ReadFile(logPath); bytes.Contains(b, []byte("churn watch lagged")) {
						log.Fatalf("%s fell behind the churn events (see %s)", im.name, logPath)
					}
					c.Impl, c.Pods, c.Rate, c.Round = im.name, pods, *churnRate, round
					run.Churn = append(run.Churn, c)
					fmt.Printf("%6d pods %4s #%d: churn %d/s  cpu %.2f cores  rss %.0fMB (peak %.0f)\n",
						pods, im.name, round+1, *churnRate, c.Cores, c.RSS, c.RSSPeak)
				}
			}
			fake.stop()
		}
	}
	if *jsonOut != "" {
		b, err := json.MarshalIndent(run, "", " ")
		if err != nil {
			log.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(*jsonOut), 0o755); err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(*jsonOut, b, 0o644); err != nil {
			log.Fatal(err)
		}
	}
	writeReport(*out, []Samples{run}, *micro)
}

// kernelArch is the machine name as uname reports it (x86_64, aarch64).
func kernelArch() string {
	var u syscall.Utsname
	if syscall.Uname(&u) != nil {
		return runtime.GOARCH
	}
	var b strings.Builder
	for _, c := range u.Machine {
		if c == 0 {
			break
		}
		b.WriteByte(byte(c))
	}
	return b.String()
}

var benchName = regexp.MustCompile(` ([a-z_]+/)`)
var startsLower = regexp.MustCompile(`^[a-z]`)

// microSection formats the criterion summary, one benchmark per line.
func microSection(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var keep []string
	for line := range strings.Lines(string(b)) {
		line = strings.TrimRight(line, "\n")
		if strings.Contains(line, "time:") || startsLower.MatchString(line) {
			keep = append(keep, strings.TrimSpace(line))
		}
	}
	joined := benchName.ReplaceAllString(strings.Join(keep, " "), "\n$1")
	return []string{"", "## Micro-benchmarks (criterion, `cargo bench -p ksm-stores --bench generate`)", "",
		"Per-object metric generation over the store-golden objects, and writing a store of 10 000 objects (one runner).",
		"", "```", joined, "```", ""}
}

type key struct {
	pods int
	impl string
}

// groupBy groups samples by (pods, impl), sorted by pods then impl.
func groupBy[T any](xs []T, k func(T) key) ([]key, map[key][]T) {
	m := map[key][]T{}
	var keys []key
	for _, x := range xs {
		kk := k(x)
		if _, ok := m[kk]; !ok {
			keys = append(keys, kk)
		}
		m[kk] = append(m[kk], x)
	}
	slices.SortFunc(keys, func(a, b key) int { return cmp.Or(cmp.Compare(a.pods, b.pods), cmp.Compare(a.impl, b.impl)) })
	return keys, m
}

func med[T any](xs []T, f func(T) float64) float64 {
	v := make([]float64, 0, len(xs))
	for _, x := range xs {
		v = append(v, f(x))
	}
	return median(v)
}

func loadsOf(rs []Result, gz bool) []*Load {
	var ls []*Load
	for _, r := range rs {
		l := r.Load
		if gz {
			l = r.LoadGz
		}
		if l != nil {
			ls = append(ls, l)
		}
	}
	return ls
}

func writeReport(path string, runs []Samples, micro string) {
	first := runs[0]
	var (
		results []Result
		churn   []Churn
		rounds  int
	)
	type cpuCount struct {
		name string
		n    int
	}
	var cpus []cpuCount
	for _, run := range runs {
		results = append(results, run.Results...)
		churn = append(churn, run.Churn...)
		rounds += run.Rounds
		name := fmt.Sprintf("%s, %d CPUs", run.CPU, run.CPUs)
		if i := slices.IndexFunc(cpus, func(c cpuCount) bool { return c.name == name }); i >= 0 {
			cpus[i].n++
		} else {
			cpus = append(cpus, cpuCount{name, 1})
		}
	}
	slices.SortStableFunc(cpus, func(a, b cpuCount) int { return cmp.Compare(b.n, a.n) })
	var machines []string
	for _, c := range cpus {
		if len(runs) > 1 {
			machines = append(machines, fmt.Sprintf("%dx %s", c.n, c.name))
		} else {
			machines = append(machines, c.name)
		}
	}
	where := fmt.Sprintf("%s, %s", first.System, strings.Join(machines, "; "))
	how := ""
	if rounds > 1 {
		desc := fmt.Sprintf("%d rounds", rounds)
		if len(runs) > 1 {
			desc = fmt.Sprintf("%d runs of %d rounds each", len(runs), first.Rounds)
		}
		where = fmt.Sprintf("%s (%d samples per implementation and scale), %s, on: %s", desc, rounds, first.System,
			strings.Join(machines, "; "))
		how = " Every column is the median over the samples. Within a round Go and Rust run back to back, " +
			"alternating which goes first."
	}
	var L []string
	add := func(s ...string) { L = append(L, s...) }
	add("# Benchmarks: kube-state-metrics (Go) vs kube-state-met.rs (Rust)", "",
		fmt.Sprintf("Generated by `bench/run.sh` on %s, %s. Both binaries ran against %s, default resources, %d scrapes each.%s",
			first.Date, where, first.Source, first.Scrapes, how), "",
		"Latency (one client, scrapes back to back) and memory:", "",
		"| Pods | Impl | Sync (s) | p50 (ms) | p90 (ms) | p99 (ms) | gzip p50 (ms) | gzip p90 (ms) | gzip p99 (ms) | Body (MB) | gzip body (MB) | CPU/scrape (ms) | CPU/gzip scrape (ms) | RSS after sync (MB) | Peak RSS, 1 client (MB) | Peak RSS (MB) | RSS end (MB) | CPU total (s) |",
		"| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |")
	keys, groups := groupBy(results, func(r Result) key { return key{r.Pods, r.Impl} })
	for _, k := range keys {
		rs := groups[k]
		m := func(f func(Result) float64) float64 { return med(rs, f) }
		add(fmt.Sprintf("| %d | %s | %.2f | %.1f | %.1f | %.1f | %.1f | %.1f | %.1f | %.1f | %.1f | %.0f | %.0f | %.0f | %.0f | %.0f | %.0f | %.1f |",
			k.pods, k.impl, m(func(r Result) float64 { return r.SyncS }),
			m(func(r Result) float64 { return r.P50 }), m(func(r Result) float64 { return r.P90 }),
			m(func(r Result) float64 { return r.P99 }), m(func(r Result) float64 { return r.GzP50 }),
			m(func(r Result) float64 { return r.GzP90 }), m(func(r Result) float64 { return r.GzP99 }),
			m(func(r Result) float64 { return float64(r.Bytes) / mib }), m(func(r Result) float64 { return float64(r.GzBytes) / mib }),
			m(func(r Result) float64 { return r.CPUScrape }), m(func(r Result) float64 { return r.CPUGz }),
			m(func(r Result) float64 { return r.RSSSync }), m(func(r Result) float64 { return r.RSSSeqPeak }),
			m(func(r Result) float64 { return r.RSSPeak }), m(func(r Result) float64 { return r.RSSEnd }),
			m(func(r Result) float64 { return r.CPUS })))
	}
	if slices.ContainsFunc(results, func(r Result) bool { return r.Load != nil }) {
		add("", fmt.Sprintf("Throughput: %d clients scrape back to back for %ds, plain then gzip "+
			"(cores: the process' CPU time over the run; CPU/scrape: CPU time per completed scrape).", first.Clients, first.LoadSeconds), "",
			"| Pods | Impl | Encoding | Scrapes/s | MB/s | p50 (ms) | p99 (ms) | Cores | CPU/scrape (ms) |",
			"| ---: | --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |")
		for _, k := range keys {
			for _, enc := range []string{"plain", "gzip"} {
				ls := loadsOf(groups[k], enc == "gzip")
				if len(ls) == 0 {
					continue
				}
				m := func(f func(*Load) float64) float64 { return med(ls, f) }
				add(fmt.Sprintf("| %d | %s | %s | %.2f | %.0f | %.0f | %.0f | %.2f | %.0f |", k.pods, k.impl, enc,
					m(func(l *Load) float64 { return l.RPS }), m(func(l *Load) float64 { return l.MBPS }),
					m(func(l *Load) float64 { return l.P50 }), m(func(l *Load) float64 { return l.P99 }),
					m(func(l *Load) float64 { return l.Cores }), m(func(l *Load) float64 { return l.CPUPerScrape })))
			}
		}
	}

	// Ratios per round: Go and Rust from the same run and round were measured
	// back to back on one machine.
	type pairKey struct{ pods, run, round int }
	pairs := map[pairKey]map[string]Result{}
	for _, r := range results {
		pk := pairKey{r.Pods, r.Run, r.Round}
		if pairs[pk] == nil {
			pairs[pk] = map[string]Result{}
		}
		pairs[pk][r.Impl] = r
	}
	lower := func(f func(Result) float64) func(g, r Result) (float64, bool) {
		return func(g, r Result) (float64, bool) {
			if f(r) == 0 {
				return 0, false
			}
			return f(g) / f(r), true
		}
	}
	higher := func(gz bool) func(g, r Result) (float64, bool) {
		return func(g, r Result) (float64, bool) {
			gl, rl := g.Load, r.Load
			if gz {
				gl, rl = g.LoadGz, r.LoadGz
			}
			if gl == nil || rl == nil || gl.RPS == 0 {
				return 0, false
			}
			return rl.RPS / gl.RPS, true
		}
	}
	cols := []struct {
		name  string
		ratio func(g, r Result) (float64, bool)
	}{
		{"Sync", lower(func(r Result) float64 { return r.SyncS })},
		{"p50", lower(func(r Result) float64 { return r.P50 })},
		{"p99", lower(func(r Result) float64 { return r.P99 })},
		{"gzip p50", lower(func(r Result) float64 { return r.GzP50 })},
		{"gzip p99", lower(func(r Result) float64 { return r.GzP99 })},
		{"CPU/scrape", lower(func(r Result) float64 { return r.CPUScrape })},
		{"CPU/gzip scrape", lower(func(r Result) float64 { return r.CPUGz })},
		{"Throughput", higher(false)},
		{"gzip throughput", higher(true)},
		{"Peak RSS", lower(func(r Result) float64 { return r.RSSPeak })},
		{"RSS end", lower(func(r Result) float64 { return r.RSSEnd })},
	}
	ranged := rounds > 1
	header, sep := "| Pods |", "| ---: |"
	for _, c := range cols {
		header += " " + c.name + " |"
		sep += " ---: |"
	}
	note := ""
	if ranged {
		note = "; median of the per-round ratios, min-max in brackets"
	}
	add("", "Ratios (Go / Rust, throughput Rust / Go; above 1 means Rust is better"+note+"):", "", header, sep)
	var podList []int
	for _, k := range keys {
		if !slices.Contains(podList, k.pods) {
			podList = append(podList, k.pods)
		}
	}
	for _, pods := range podList {
		var rows []map[string]Result
		for pk, p := range pairs {
			_, g := p["go"]
			_, r := p["rust"]
			if pk.pods == pods && g && r {
				rows = append(rows, p)
			}
		}
		if len(rows) == 0 {
			continue
		}
		line := fmt.Sprintf("| %d |", pods)
		for _, c := range cols {
			var xs []float64
			for _, p := range rows {
				if x, ok := c.ratio(p["go"], p["rust"]); ok {
					xs = append(xs, x)
				}
			}
			switch {
			case len(xs) == 0:
				line += " - |"
			case ranged && len(xs) > 1:
				line += fmt.Sprintf(" %.2fx (%.2f-%.2f) |", median(xs), slices.Min(xs), slices.Max(xs))
			default:
				line += fmt.Sprintf(" %.2fx |", xs[0])
			}
		}
		add(line)
	}
	if len(churn) > 0 {
		add("", fmt.Sprintf("Event load: the fake API server modifies %d pods per second (MODIFIED watch events); "+
			"CPU averaged over %ds after sync, no scrapes.", churn[0].Rate, first.ChurnSeconds), "",
			"| Pods | Impl | Events/s | CPU (cores) | RSS (MB) | Peak RSS (MB) |",
			"| ---: | --- | ---: | ---: | ---: | ---: |")
		ckeys, cg := groupBy(churn, func(c Churn) key { return key{c.Pods, c.Impl} })
		for _, k := range ckeys {
			cs := cg[k]
			add(fmt.Sprintf("| %d | %s | %d | %.2f | %.0f | %.0f |", k.pods, k.impl, cs[0].Rate,
				med(cs, func(c Churn) float64 { return c.Cores }), med(cs, func(c Churn) float64 { return c.RSS }),
				med(cs, func(c Churn) float64 { return c.RSSPeak })))
		}
	}
	notes := "a real API server answers, so it includes the API server's list time. " +
		"The Go client lists in protobuf, the Rust client in JSON."
	if strings.Contains(first.Source, "fake API server") {
		notes = "the fake API server answers instantly, so it measures kube-state-metrics' own processing. " +
			"The Go client requests protobuf but the fake server answers JSON, as it does for the Rust client."
	}
	add("", "Notes: the sync time includes process start and the first full list of every resource; "+notes, "")
	if micro != "" {
		add(microSection(micro)...)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(L, "\n")), 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("wrote %s\n", path)
}
