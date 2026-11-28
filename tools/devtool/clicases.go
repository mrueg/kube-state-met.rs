package main

// cli-cases records the Go kube-state-metrics command line behaviour as test
// tables: OUT_DIR/cli_cases.json (runs the Go binary) and
// OUT_DIR/options_go_cases.json (runs the harness built against pkg/options,
// tools/golden-go/options/main.go). tools/golden-go/options/run.sh runs it.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// cliArgs are the command lines run against the Go binary.
var cliArgs = [][]string{
	{}, {"-h"}, {"--help"}, {"--help=true"}, {"--help=false"}, {"-h=x"}, {"--help=x"}, {"-h", "--port=abc"},
	{"--port=abc", "-h"}, {"help"}, {"help", "version"}, {"help", "help"}, {"help", "-h"}, {"help", "completion"},
	{"help", "bogus"}, {"help", "bogus", "extra"}, {"help", "version", "extra"}, {"help", "--port"}, {"help", "-v"},
	{"help", "--", "--port", "version"}, {"help", "comp"}, {"help", "c"},
	{"version"}, {"version", "extra"}, {"version", "-h"}, {"version", "--help"}, {"version", "--help=false"},
	{"version", "--port", "1"}, {"--port", "1", "version"}, {"-v", "2", "version"}, {"--port", "version"},
	{"--auth-filter", "version"}, {"version", "--", "x"},
	{"completion"}, {"completion", "bash"}, {"completion", "zsh"}, {"completion", "fish"}, {"completion", "foo"},
	{"completion", "bash", "zsh"}, {"comp", "bash"}, {"c", "fish"}, {"completion", "-h"}, {"completion", "bash", "-h"},
	{"comp", "-h"}, {"completion", "--no-descriptions", "bash"}, {"completion", "--", "bash"},
	{"foo"}, {"foo", "bar"}, {"-"}, {""}, {"--", "foo"}, {"--port=1", "--", "foo"}, {"--"}, {"--port=1", "--"},
	{"--bogus"}, {"--bogus=1"}, {"-x"}, {"-x=1"}, {"-\u00e9"}, {"-h\u00e9"}, {"---x"}, {"--=x"}, {"--port abc"},
	{"--port"}, {"--port", "abc"}, {"--port=abc"}, {"--port=0x1F"}, {"--port=010"}, {"--port=8_080"}, {"--port=_8"},
	{"--port=99999999999999999999"}, {"--port=-1"}, {"--port="}, {"--port", ""},
	{"--telemetry-port=x"}, {"--total-shards=0"}, {"--total-shards=-3"}, {"--total-shards=x"}, {"--total-shards=2", "--shard=1"},
	{"--total-shards=2", "--shard=2"}, {"--shard=-1"}, {"--shard=2147483648"}, {"--shard=x"}, {"--shard=5"},
	{"--object-limit=-1"}, {"--object-limit=1.5"}, {"--object-limit=100"},
	{"--auto-gomemlimit-ratio=0"}, {"--auto-gomemlimit-ratio=1"}, {"--auto-gomemlimit-ratio=1.5"}, {"--auto-gomemlimit-ratio=-0.5"},
	{"--auto-gomemlimit-ratio=nan"}, {"--auto-gomemlimit-ratio=inf"}, {"--auto-gomemlimit-ratio=-Inf"}, {"--auto-gomemlimit-ratio=abc"},
	{"--auto-gomemlimit-ratio=1e400"}, {"--auto-gomemlimit-ratio=0x1p-1"}, {"--auto-gomemlimit-ratio=.5"}, {"--auto-gomemlimit-ratio=1e-7"},
	{"--auto-gomemlimit-ratio=0.0078125"}, {"--auto-gomemlimit-ratio=2e10"},
	{"--auto-gomemlimit-refresh-interval=-1s"}, {"--auto-gomemlimit-refresh-interval=-1.5ms"}, {"--auto-gomemlimit-refresh-interval=1m"},
	{"--auto-gomemlimit-refresh-interval=1"}, {"--auto-gomemlimit-refresh-interval=abc"}, {"--auto-gomemlimit-refresh-interval=1x"},
	{"--auto-gomemlimit-refresh-interval=-0"}, {"--auto-gomemlimit-refresh-interval=9999999999h"},
	{"--server-read-timeout=-5s"}, {"--server-read-timeout=.s"}, {"--server-read-timeout=1\u00b5s"}, {"--shutdown-delay=1h1h"},
	{"--auth-filter"}, {"--auth-filter=false"}, {"--auth-filter=0"}, {"--auth-filter=T"}, {"--auth-filter=yes"}, {"--auth-filter", "false"},
	{"--auto-gomemlimit"}, {"--enable-gzip-encoding=x"},
	{"--node=n"}, {"--node=n", "--resources=pods"}, {"--node=n", "--resources=pods,secrets"}, {"--node=n", "--resources=secrets", "--shard=3"},
	{"--resources=pods", "--resources=secrets"}, {"--metric-labels-allowlist=pods=[a**]"}, {"--metric-labels-allowlist=pods"},
	{"--metric-labels-allowlist=pods=[a],"}, {"--metric-annotations-allowlist=pods=[a,,b]"}, {"--metric-labels-allowlist="},
	{"-v", "2"}, {"-v=2"}, {"-v2"}, {"--v=3", "-v=4"}, {"-v"}, {"-v", "x"}, {"-vh"}, {"-hv"}, {"-hv", "2"}, {"-v", "99999999999"},
	{"--v"}, {"--v="}, {"-test.v"}, {"--test.v"},
	{"--stderrthreshold=foo"}, {"--stderrthreshold=warning"}, {"--stderrthreshold=7"}, {"--alsologtostderrthreshold=x"},
	{"--log_file_max_size=x"}, {"--log_file_max_size=-1"}, {"--log_file_max_size=99999999999999999999"}, {"--log_file_max_size=0x10"},
	{"--add_dir_header=x"}, {"--add_dir_header=1"}, {"--logtostderr=false"}, {"--logtostderr"}, {"--one_output=TRUE"},
	{"--skip_headers"}, {"--skip_log_headers=f"}, {"--legacy_stderr_threshold_behavior"},
	{"--vmodule=a=1,b=2"}, {"--vmodule=a"}, {"--vmodule=a=x"}, {"--vmodule=a=-1"}, {"--vmodule=,"}, {"--vmodule=a=1=2"},
	{"--log_backtrace_at=foo.go:12"}, {"--log_backtrace_at=foo:12"}, {"--log_backtrace_at=foo.go:0"}, {"--log_backtrace_at=foo.go:x"},
	{"--log_backtrace_at="}, {"--log_dir=/tmp", "--log_file=/tmp/x"},
	{"--log-dir=/tmp"}, {"--namespaces=a,b", "--namespaces-denylist=c"},
}

// shellCases run with $SHELL set to shell (nil: unset).
var shellCases = []struct {
	args  []string
	shell *string
}{
	{[]string{"completion", "-h"}, ptr("/bin/zsh")}, {[]string{"completion", "-h"}, ptr("/usr/bin/fish")},
	{[]string{"completion", "-h"}, ptr("bash")}, {[]string{"completion", "-h"}, ptr("/bin/tcsh")},
	{[]string{"completion", "-h"}, ptr("")}, {[]string{"completion", "-h"}, nil},
	{[]string{"help", "completion"}, nil},
}

func ptr[T any](v T) *T { return &v }

var errRe = regexp.MustCompile(`"Running kube-state-metrics failed" err="((?:[^"\\]|\\.)*)"`)

// goUnquote undoes Go's %q quoting of klog's err="..." value.
func goUnquote(s string) string {
	var raw []byte
	for i := 0; i < len(s); {
		c := s[i]
		if c != '\\' {
			raw = append(raw, c)
			i++
			continue
		}
		n := s[i+1]
		switch {
		case n == '"' || n == '\\' || n == '\'':
			raw = append(raw, n)
			i += 2
		case strings.IndexByte("abfnrtv", n) >= 0:
			raw = append(raw, map[byte]byte{'a': '\a', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v'}[n])
			i += 2
		case n == 'x':
			v, _ := strconv.ParseUint(s[i+2:i+4], 16, 8)
			raw = append(raw, byte(v))
			i += 4
		case n == 'u':
			v, _ := strconv.ParseUint(s[i+2:i+6], 16, 32)
			raw = utf8.AppendRune(raw, rune(v))
			i += 6
		case n == 'U':
			v, _ := strconv.ParseUint(s[i+2:i+10], 16, 32)
			raw = utf8.AppendRune(raw, rune(v))
			i += 10
		default:
			fatal("cannot unquote %q", s)
		}
	}
	return validUTF8(raw)
}

func runCLI(goBin string, args []string, shell *string) *Obj {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "KUBERNETES_") && !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "SHELL=") {
			env = append(env, kv)
		}
	}
	env = append(env, "HOME=/nonexistent")
	if shell != nil {
		env = append(env, "SHELL="+*shell)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, args...)
	cmd.Env, cmd.Dir = env, "/"
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ctx.Err() != nil {
			fatal("%s %q: %v", goBin, args, err)
		}
		code = ee.ExitCode()
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			code = -int(ws.Signal())
		}
	}
	if !utf8.Valid(stdout.Bytes()) || !utf8.Valid(stderr.Bytes()) {
		fatal("%q: output is not UTF-8", args)
	}
	out, errOut := stdout.String(), stderr.String()
	var sh any
	if shell != nil {
		sh = *shell
	}
	c := newObj("args", slices.Clone(args), "shell", sh, "exit", code)
	if m := errRe.FindStringSubmatch(errOut); m != nil {
		c.Set("err", goUnquote(m[1]))
	} else if strings.Contains(errOut, "Starting kube-state-metrics") || (code != 0 && out == "") {
		// A raised -stderrthreshold hides the "Starting" line.
		c.Set("run", true)
	} else {
		if strings.HasPrefix(out, "kube-state-metrics, version") {
			out = "<version>\n"
		}
		c.Set("stdout", out)
	}
	return c
}

// harness requests

func yamlReq(yaml string, args []string, op string) *Obj {
	if args == nil {
		args = []string{}
	}
	return newObj("op", op, "args", args, "yaml", yaml)
}

func harnessRequests() []*Obj {
	var H []*Obj
	y := func(yaml string, args ...string) { H = append(H, yamlReq(yaml, args, "yaml")) }
	conf := func(yaml string, args ...string) { H = append(H, yamlReq(yaml, args, "configure")) }
	y("")
	y("# just a comment\n")
	y("~")
	y("foo")
	y("[1, 2]")
	y("port: 1234\nhost: 0.0.0.0\n")
	y("port: '1234'")
	y("port: 1.9")
	y("port: 0x10\ntelemetry_port: 0o17\ntotal_shards: 3")
	y("port: abc\nhost: kept-after-error")
	y("port: ~\nhost:\n")
	y("port: [1]")
	y("shard: 2147483648")
	y("shard: -5")
	y("object_limit: 9223372036854775807")
	y("object_limit: 9223372036854775808")
	y("auto-gomemlimit-ratio: 0.5")
	y("auto-gomemlimit-ratio: 1")
	y("auto-gomemlimit-ratio: '0.5'")
	y("auto-gomemlimit-ratio: .inf")
	y("auto-gomemlimit-refresh-interval: 1m")
	y("auto-gomemlimit-refresh-interval: -1m")
	y("auto-gomemlimit-refresh-interval: 60")
	y("server_read_timeout: 2m\nserver_write_timeout: 3s\nserver_idle_timeout: 1h\nserver_read_header_timeout: 1ms\nshutdown_delay: 10s")
	y("server_read_timeout: abc")
	y("server_read_timeout: 0")
	y("server_read_timeout: -5s")
	y("auth_filter: true\nauto-gomemlimit: yes\ncustom_resources_only: On\nenable_gzip_encoding: Y\nhelp: True\ntrack_unscheduled_pods: TRUE\nuse_api_server_cache: n")
	y("auth_filter: 'true'")
	y("auth_filter: 'yes'")
	y("auth_filter: 1")
	y("auth_filter: [true]")
	y("continue_without_config: true\ncontinue_without_custom_resource_state_config_file: true")
	y("apiserver: https://x\nkubeconfig: /k\nnamespace: ns\nnode: n1\npod: p\ntls_config: /t\ntelemetry_host: 127.0.0.1\nconfig: /c\ncustom_resource_config: 'a: b'")
	y("apiserver: 0x10")
	y("apiserver: 1.50")
	y("apiserver: true")
	y("apiserver: {a: b}")
	y("custom_resource_state_config_file: /new\ncustom_resource_config_file: /old")
	y("custom_resource_config_file: /old")
	y("CustomResourceConfigFile: /ignored\nPort: 1")
	y("unknown_key: 1\nport: 2")
	y("port: 1\nport: 2")
	y("resources: {pods: {}, secrets: {}}", "--resources=configmaps")
	y("resources: {pods: ~, secrets: }", "--resources=configmaps")
	y("resources: ~", "--resources=configmaps")
	y("resources: [pods]", "--resources=configmaps")
	y("resources: {pods: 1}", "--resources=configmaps")
	y("resources: {pods: {x: 1}}")
	y("metric_allowlist: {kube_pod_info: {}}\nmetric_denylist: {kube_pod_labels: {}}\nmetric_opt_in_list: {a: {}}", "--metric-allowlist=x", "--metric-denylist=y")
	y("namespaces: [a, b]\nnamespaces_denylist: [c]", "--namespaces=x", "--namespaces-denylist=y")
	y("namespaces: [a, ~, b]")
	y("namespaces: ~", "--namespaces=x")
	y("namespaces: a")
	y("namespaces: [[a]]")
	y("namespaces: [1, 0x10, true]")
	y("labels_allow_list: {pods: [a, b]}", "--metric-labels-allowlist=nodes=[c],pods=[d]")
	y("labels_allow_list: {pods: ~}", "--metric-labels-allowlist=nodes=[c]")
	y("labels_allow_list: ~", "--metric-labels-allowlist=nodes=[c]")
	y("labels_allow_list: {pods: ['a*b*']}\nport: 1")
	y("port: 1\nlabels_allow_list: {pods: ['a*b*']}\nhost: h")
	y("annotations_allow_list: {pods: ['*']}\nlabels_allow_list: {nodes: ['x*']}")
	y("annotations_allow_list: {pods: a}\nport: 3")
	y("annotations_allow_list: [a]")
	y("annotations_allow_list: {pods: [a, ~, b]}")
	y("port: 1\n---\nport: 2\n")
	y("port: 1\n  bad: indentation\n")
	y("a: &x 5\nport: *x\n")
	y("port: 1\n", "--port=2", "--host=h")
	// configureResourcesAndMetrics
	conf("", "--resources=a")
	conf("resources: {pod: {}, service: {}}\nmetric_allowlist: {kube_pod_info: {}}\nmetric_denylist: {kube_pod_labels: {}}\nmetric_opt_in_list: {kube_pod_status_phase: {}}\nlabels_allow_list: {labelX: [foo, bar]}\nannotations_allow_list: {annotationY: [baz]}\n",
		"--resources=oldresource", "--metric-allowlist=oldallow", "--metric-denylist=olddeny", "--metric-opt-in-list=oldoptin",
		"--metric-labels-allowlist=oldlabel=[oldvalue]", "--metric-annotations-allowlist=oldannotation=[oldvalue]")
	conf("resources: {}\nport: 5", "--resources=a")
	conf("resources: {b: {}}\nport: abc", "--resources=a")
	conf("port: 1", "--custom-resource-state-config-file=/x")

	// Options after flag parsing only.
	for _, args := range [][]string{
		{}, {"--port=0x1F", "--telemetry-port=010", "--total-shards=8_0", "--shard=-0", "--object-limit=+5"},
		{"--resources=pods, secrets,,", "--resources=nodes"}, {"--namespaces=a, b", "--namespaces=a"},
		{"--metric-allowlist=a", "--metric-allowlist=b,a", "--metric-denylist= c ", "--metric-opt-in-list=d"},
		{"--metric-labels-allowlist=pods=[a,b],nodes=[]", "--metric-labels-allowlist=deployments=[ x , y ]"},
		{"--metric-annotations-allowlist= pods =[ a ],pods=[b]"}, {"--metric-labels-allowlist=pods=[ ]"},
		{"--auto-gomemlimit-ratio=1_0.5e-1", "--auto-gomemlimit-refresh-interval=1.5h", "--server-read-timeout=1h2m3.004005006s",
			"--server-write-timeout=-1s", "--server-idle-timeout=+2m", "--server-read-header-timeout=.5s", "--shutdown-delay=1us"},
		{"--auto-gomemlimit-refresh-interval=-90s"},
		{"--apiserver=a", "--kubeconfig=b", "--host=c", "--telemetry-host=d", "--pod=e", "--pod-namespace=f", "--node=g",
			"--tls-config=h", "--config=i", "--custom-resource-state-config=j", "--custom-resource-state-config-file=k"},
		{"--auth-filter", "--auto-gomemlimit", "--continue-without-config", "--continue-without-custom-resource-state-config-file",
			"--custom-resource-state-only", "--enable-gzip-encoding", "--track-unscheduled-pods", "--use-apiserver-cache"},
	} {
		y("", args...)
	}

	for _, s := range []string{"", "0", "-0", "+0", "1", "1s", "1.5h", "-1.5h", "1h2m3s4ms5us6ns", "1\u00b5s", "1\u03bcs", "1us", ".5s", "5.s", ".s",
		"1.0000000000000000001s", "0.1h", "1e3s", "1x", "1s2", "s", "-", "+", "2562047h47m16.854775807s",
		"2562047h47m16.854775808s", "-2562047h47m16.854775808s", "9223372036854775807ns", "9223372036854775808ns",
		"99999999999999999999ns", "1\u00e9", "\u00e9", "1h\t", " 1h", "1H", "3.000000001s", "0.000000001s",
		"1.9999999999999999999999h"} {
		H = append(H, newObj("op", "dur", "s", s))
	}
	for _, s := range []string{"", "0", "-0", "+1", "0x", "0x1F", "0X1f", "0o17", "0O17", "017", "08", "0b101", "0b2", "1_000", "_1", "1_",
		"0x_1F", "0_7", "1__0", "abc", "9223372036854775807", "9223372036854775808", "-9223372036854775808",
		"-9223372036854775809", "2147483647", "2147483648", "99999999999999999999x", "1e3", " 1", "+-1", "\u0661"} {
		H = append(H, newObj("op", "int", "s", s, "bits", 64), newObj("op", "int", "s", s, "bits", 32), newObj("op", "uint", "s", s))
	}
	for _, s := range []string{"", "0", "1", "-1", "+1.5", "1.", ".5", ".", "1e", "1e+", "1e-5", "1E5", "1e400", "-1e400", "1e-400", "inf", "+Inf",
		"-INFINITY", "infinity", "infin", "nan", "NaN", "+nan", "-nan", "0x1p-2", "0x1.8p1", "0x1", "0x.p1", "0X1P+3",
		"1_000.5", "1__0", "_1", "1_e5", "0x_1p0", "abc", "1.2.3", "0.9", "1e308", "1.7976931348623157e308",
		"1.7976931348623159e308", "4.9e-324", "2.4e-324", "0.1e1_0", "1e_1", "0x1p1_0"} {
		H = append(H, newObj("op", "float", "s", s))
	}
	for _, s := range []string{"1", "t", "T", "TRUE", "true", "True", "0", "f", "F", "FALSE", "false", "False", "yes", "", "tRUE"} {
		H = append(H, newObj("op", "bool", "s", s))
	}
	for _, s := range []string{"abc", "a\"b", "a\\b", "\n\t\r\a\b\f\v", "\x00\x01\x7f", "\u00e9", "\u00a0", "\u200b", "\U0001F600", "\ufeff", "\U000e0001"} {
		H = append(H, newObj("op", "quote", "s", s))
	}
	for _, f := range []float64{0.0, 0.9, 1.5, -0.5, 0.0078125, 1e-7, 2e10, 123456.1234565, 0.0000005, 2.5e-6, 1e21} {
		H = append(H, newObj("op", "fmtf", "f", pyFloat(f)))
	}
	for _, sels := range [][]string{{}, {""}, {"", ""}, {"a=b"}, {"b=1,a=2"}, {"", "spec.nodeName=n"}, {"metadata.namespace!=a,metadata.namespace!=b", "spec.nodeName=n"},
		{"metadata.namespace!=z,metadata.namespace!=a", ""}, {"a==b"}, {"a"}, {"a=b=c"}, {"a=\\x"}, {"a=b\\"}, {"a=b\\,c"},
		{"=", "a=b"}, {"c=1", "b=2", "a=3"}, {"x=1,,y=2"}, {",", "a=1"}, {"a=1", "bad"}, {"\u00e9=\u00fc,b!=c"}, {"a!=", "=b"}} {
		H = append(H, newObj("op", "merge", "sels", sels))
	}
	for _, c := range []struct {
		ns   []string
		node string
	}{{[]string{}, ""}, {[]string{"a"}, ""}, {[]string{"b", "a"}, "n"}, {[]string{"a,b", "c=d", "e\\f"}, "x,y=z"}} {
		H = append(H, newObj("op", "selectors", "ns", c.ns, "node", c.node))
	}
	for _, s := range []string{"", "pods=[a,b]", "pods=[a,b],nodes=[c]", "pods=[]", "pods=[ ]", " pods =[ a , b ]", "pods=[a,,b]", "pods=[a,]",
		"pods", "pods=[a", "pods=[a],", "pods=[a],,nodes=[b]", "pods=[a]nodes=[b]", "=[a]", "po,ds=[a]", "pods=[a=b]",
		"pods=[a[b]", "pods=[a]b]", "pods=[*]", "pods=[a*b*]", "*=[*]", "pods=[a],pods=[b]", "pods=[a] ,nodes=[b]",
		"pods=[a], nodes=[b]"} {
		H = append(H, newObj("op", "labels", "s", s))
	}
	return H
}

// fields maps the Go options fields to the Rust names, in the tables' order.
var fields = [][2]string{
	{"AnnotationsAllowList", "annotations_allow_list"}, {"LabelsAllowList", "labels_allow_list"},
	{"MetricAllowlist", "metric_allowlist"}, {"MetricDenylist", "metric_denylist"}, {"MetricOptInList", "metric_opt_in_list"},
	{"Resources", "resources"}, {"Apiserver", "apiserver"}, {"CustomResourceConfig", "custom_resource_config"},
	{"CustomResourceConfigFile", "custom_resource_config_file"},
	{"CustomResourceConfigFileDeprecated", "custom_resource_config_file_deprecated"},
	{"ContinueWithoutCustomResourceConfigFile", "continue_without_custom_resource_config_file"}, {"Host", "host"},
	{"Kubeconfig", "kubeconfig"}, {"Namespace", "namespace"}, {"Node", "node"}, {"Pod", "pod"}, {"TLSConfig", "tls_config"},
	{"TelemetryHost", "telemetry_host"}, {"Config", "config"}, {"ContinueWithoutConfig", "continue_without_config"},
	{"Namespaces", "namespaces"}, {"NamespacesDenylist", "namespaces_denylist"}, {"AutoGoMemlimitRatio", "auto_go_memlimit_ratio"},
	{"Port", "port"}, {"TelemetryPort", "telemetry_port"}, {"TotalShards", "total_shards"},
	{"ServerReadTimeout", "server_read_timeout"}, {"ServerWriteTimeout", "server_write_timeout"},
	{"ServerIdleTimeout", "server_idle_timeout"}, {"ServerReadHeaderTimeout", "server_read_header_timeout"},
	{"ShutdownDelay", "shutdown_delay"}, {"AutoGoMemlimitRefreshInterval", "auto_go_memlimit_refresh_interval"},
	{"Shard", "shard"}, {"AutoGoMemlimit", "auto_go_memlimit"}, {"CustomResourcesOnly", "custom_resources_only"},
	{"EnableGZIPEncoding", "enable_gzip_encoding"}, {"Help", "help"}, {"TrackUnscheduledPods", "track_unscheduled_pods"},
	{"UseAPIServerCache", "use_api_server_cache"}, {"ObjectLimit", "object_limit"}, {"AuthFilter", "auth_filter"},
}

var clamped = []string{"server_read_timeout", "server_write_timeout", "server_idle_timeout", "server_read_header_timeout", "shutdown_delay"}

// truthy is Python's truth value of a decoded JSON value.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case *Obj:
		return len(v.Keys()) > 0
	case pyInt:
		return v != "0"
	case pyFloat:
		return v != 0
	}
	return true
}

// listsOrEmpty is {k: l or [] for k, l in (v or {}).items()}.
func listsOrEmpty(v any) *Obj {
	out := newObj()
	if o, ok := v.(*Obj); ok {
		for _, k := range o.Keys() {
			l, _ := o.Get(k)
			if !truthy(l) {
				l = []any{}
			}
			out.Set(k, l)
		}
	}
	return out
}

// canon turns the Go options into the Rust field names and shapes.
func canon(opts *Obj, ratio any, hasRatio bool) *Obj {
	out := newObj()
	for _, f := range fields {
		v, ok := opts.Get(f[0])
		if !ok {
			fatal("harness options lack %s", f[0])
		}
		switch rs := f[1]; {
		case rs == "metric_allowlist" || rs == "metric_denylist" || rs == "metric_opt_in_list" || rs == "resources":
			keys := []any{}
			if o, ok := v.(*Obj); ok {
				for _, k := range slices.Sorted(slices.Values(o.Keys())) {
					keys = append(keys, k)
				}
			}
			v = keys
		case rs == "annotations_allow_list" || rs == "labels_allow_list":
			v = listsOrEmpty(v)
		case rs == "namespaces" || rs == "namespaces_denylist":
			if !truthy(v) {
				v = []any{}
			}
		case slices.Contains(clamped, rs):
			if n, ok := v.(pyInt); ok && strings.HasPrefix(string(n), "-") {
				v = pyInt("0")
			}
		}
		out.Set(f[1], v)
	}
	if hasRatio && ratio != nil {
		out.Set("auto_go_memlimit_ratio", ratio)
	}
	return out
}

func writeJSON(path string, v any) {
	if err := os.WriteFile(path, []byte(dumpPy(v, " ", false, false)+"\n"), 0o644); err != nil {
		fatal("%v", err)
	}
}

func runCLICases(args []string) int {
	if len(args) != 3 {
		fatal("usage: devtool cli-cases GO_BINARY HARNESS OUT_DIR")
	}
	goBin, harness, out := args[0], args[1], args[2]

	var cli []any
	for _, a := range cliArgs {
		cli = append(cli, runCLI(goBin, a, ptr("/bin/bash")))
	}
	for _, c := range shellCases {
		cli = append(cli, runCLI(goBin, c.args, c.shell))
	}
	writeJSON(filepath.Join(out, "cli_cases.json"), cli)

	var in strings.Builder
	for _, h := range harnessRequests() {
		in.WriteString(dumpPy(h, "", true, false))
		in.WriteByte('\n')
	}
	cmd := exec.Command(harness)
	cmd.Stdin = strings.NewReader(in.String())
	cmd.Stderr = os.Stderr
	stdout, err := cmd.Output()
	if err != nil {
		fatal("%s: %v", harness, err)
	}
	var results []any
	for line := range strings.Lines(string(stdout)) {
		v, err := parsePy(line)
		if err != nil {
			fatal("harness output %q: %v", line, err)
		}
		r := v.(*Obj)
		reqV, _ := r.Pop("req")
		req := reqV.(*Obj)
		if opts, ok := r.Get("opts"); ok {
			ratio, hasRatio := r.Pop("ratio")
			r.Set("opts", canon(opts.(*Obj), ratio, hasRatio))
			if _, ok := r.Pop("nil"); !ok {
				fatal("harness result lacks nil")
			}
		}
		if op, _ := req.Get("op"); op == "labels" {
			if lv, ok := r.Get("v"); ok && lv != nil {
				r.Set("v", listsOrEmpty(lv))
			}
		}
		results = append(results, newObj("req", req, "res", r))
	}
	writeJSON(filepath.Join(out, "options_go_cases.json"), results)
	fmt.Println(len(cli), "cli cases,", len(results), "harness cases")
	return 0
}
