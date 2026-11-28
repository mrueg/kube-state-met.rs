package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// allResources is every built-in resource, the default --resources.
const allResources = "certificatesigningrequests,clusterrolebindings,clusterroles,configmaps,cronjobs,daemonsets,deployments," +
	"endpoints,endpointslices,horizontalpodautoscalers,ingressclasses,ingresses,jobs,leases,limitranges," +
	"mutatingadmissionpolicies,mutatingadmissionpolicybindings,mutatingwebhookconfigurations,namespaces," +
	"networkpolicies,nodes,persistentvolumeclaims,persistentvolumes,poddisruptionbudgets,pods,replicasets," +
	"replicationcontrollers,resourcequotas,rolebindings,roles,secrets,serviceaccounts,services,statefulsets," +
	"storageclasses,validatingadmissionpolicies,validatingadmissionpolicybindings,validatingwebhookconfigurations," +
	"volumeattachments,volumeattributesclasses"

// family is one metric family of a scrape: HELP and TYPE lines and its
// sample lines, sorted (ADR-003 compares them as a multiset).
type family struct {
	help, typ string
	lines     []string
}

func (f family) equal(g family) bool {
	return f.help == g.help && f.typ == g.typ && slices.Equal(f.lines, g.lines)
}

// name is the family's metric name, or its HELP text if it has none.
func (f family) name() string {
	if strings.HasPrefix(f.help, "# HELP") {
		if fs := strings.Split(f.help, " "); len(fs) > 2 {
			return fs[2]
		}
	}
	return f.help
}

// families splits an exposition into families, in order.
func families(text string) []family {
	var out []*family
	var cur *family
	for l := range strings.Lines(text) {
		switch {
		case strings.HasPrefix(l, "# HELP"):
			cur = &family{help: l}
			out = append(out, cur)
		case strings.HasPrefix(l, "# TYPE") && cur != nil && cur.typ == "":
			cur.typ = l
		case strings.HasPrefix(l, "# EOF"):
			out = append(out, &family{help: "EOF"})
		default:
			if cur == nil {
				cur = &family{}
				out = append(out, cur)
			}
			cur.lines = append(cur.lines, l)
		}
	}
	fs := make([]family, len(out))
	for i, f := range out {
		slices.Sort(f.lines)
		fs[i] = *f
	}
	return fs
}

// only is the lines of a not in b, at most n.
func only(a, b []string, n int) []string {
	var out []string
	for _, l := range a {
		if len(out) < n && !slices.Contains(b, l) {
			out = append(out, strings.TrimRight(l, "\n"))
		}
	}
	return out
}

func compareScrapes(name, a, b string) bool {
	fa, fb := families(a), families(b)
	for i := range min(len(fa), len(fb)) {
		x, y := fa[i], fb[i]
		if !x.equal(y) {
			fmt.Printf("  %s: family %d differs\n    go: %s | %s\n    rs: %s | %s\n", name, i,
				strings.TrimSpace(x.help), strings.TrimSpace(x.typ), strings.TrimSpace(y.help), strings.TrimSpace(y.typ))
			fmt.Printf("    go only: %q\n", only(x.lines, y.lines, 4))
			fmt.Printf("    rs only: %q\n", only(y.lines, x.lines, 4))
			return false
		}
	}
	if len(fa) != len(fb) {
		fmt.Printf("  %s: %d go families vs %d rust\n", name, len(fa), len(fb))
		longer := fa
		if len(fb) > len(fa) {
			longer = fb
		}
		extra := longer[min(len(fa), len(fb))]
		fmt.Printf("    first extra: %s %q\n", strings.TrimSpace(extra.help), extra.lines[:min(2, len(extra.lines))])
		return false
	}
	lines := 0
	for _, f := range fa {
		lines += len(f.lines)
	}
	fmt.Printf("  %s: equal (%d families, %d lines)\n", name, len(fa), lines)
	return true
}

var versionRe = regexp.MustCompile(`Version: \(version=[^)]*\)`)

func runCompare(args []string) int {
	got, extra := knownFlags(args, map[string]bool{"rust": false, "go": false, "fixtures": false, "resources": false,
		"wait": false, "path": true, "telemetry-prefix": true})
	rust := flagOr(got, "rust", inRoot("target/debug/kube-state-metrics"))
	goBin := flagOr(got, "go", inRoot("target/ksm-go/kube-state-metrics"))
	fixtures := flagOr(got, "fixtures", inRoot("testdata/fixtures"))
	resources := flagOr(got, "resources", allResources)
	wait, err := strconv.ParseFloat(flagOr(got, "wait", "4"), 64)
	if err != nil {
		fatal("--wait: %v", err)
	}

	tmp := tempDir()
	logf := createLog(tmp)
	kc := filepath.Join(tmp, "kc.yaml")
	env := append(os.Environ(), "TZ=UTC")
	var ps procs
	defer func() {
		ps.stop()
		fmt.Println("logs:", logf.Name())
	}()
	startFake(&ps, logf, fixtures, kc)
	impls := []struct{ name, bin string }{{"go", goBin}, {"rust", rust}}
	ports, tports := map[string]int{}, map[string]int{}
	for _, im := range impls {
		ports[im.name], tports[im.name] = freePort(), freePort()
		a := ksmArgs(kc, ports[im.name], tports[im.name])
		a = append(a, "--enable-gzip-encoding")
		if resources != "" {
			a = append(a, "--resources="+resources)
		}
		ps.start(logf, env, im.bin, append(a, extra...)...)
	}
	// Both must listen before the sync wait starts (startup is slower on a
	// busy machine).
	deadline := time.Now().Add(60 * time.Second)
	for _, im := range impls {
		waitPort(ports[im.name], deadline)
		waitPort(tports[im.name], deadline)
	}
	time.Sleep(time.Duration(wait * float64(time.Second)))

	ok := true
	type scrapeCase struct {
		path   string
		header map[string]string
	}
	cases := []scrapeCase{{"/metrics", nil},
		{"/metrics", map[string]string{"Accept": "application/openmetrics-text; version=1.0.0"}},
		{"/metrics?resources=pods,nodes", nil}, {"/metrics?exclude_resources=pods", nil}}
	for _, p := range got["path"] {
		cases = append(cases, scrapeCase{p, nil})
	}
	for _, c := range cases {
		g, r := get(ports["go"], c.path, c.header), get(ports["rust"], c.path, c.header)
		label := c.path
		if c.header != nil {
			label += " (openmetrics)"
		}
		gct, rct := g.header.Get("Content-Type"), r.header.Get("Content-Type")
		if g.status != r.status || gct != rct {
			fmt.Printf("  %s: status/content-type go=%d %s rust=%d %s\n", label, g.status, gct, r.status, rct)
			ok = false
		}
		ok = compareScrapes(label, g.body, r.body) && ok
	}
	for _, path := range []string{"/healthz", "/livez", "/", "/nope"} {
		g, r := get(ports["go"], path, nil), get(ports["rust"], path, nil)
		norm := func(s string) string { return versionRe.ReplaceAllString(s, "Version: (VERSION)") }
		same := g.status == r.status && norm(g.body) == norm(r.body) &&
			g.header.Get("Content-Type") == r.header.Get("Content-Type")
		if same {
			fmt.Printf("  %s: equal\n", path)
		} else {
			fmt.Printf("  %s: differs: go %d %q rust %d %q\n", path, g.status, head(g.body, 60), r.status, head(r.body, 60))
		}
		ok = ok && same
	}
	for _, prefix := range got["telemetry-prefix"] {
		sel := func(s string) []string {
			var out []string
			for l := range strings.Lines(s) {
				if strings.HasPrefix(l, prefix) {
					out = append(out, strings.TrimRight(l, "\n"))
				}
			}
			slices.Sort(out)
			return out
		}
		g, r := sel(get(tports["go"], "/metrics", nil).body), sel(get(tports["rust"], "/metrics", nil).body)
		if slices.Equal(g, r) {
			fmt.Printf("  telemetry %s*: equal (%d lines)\n", prefix, len(g))
		} else {
			fmt.Printf("  telemetry %s*: differs: go %q rust %q\n", prefix, g, r)
			ok = false
		}
	}
	if ok {
		return 0
	}
	return 1
}

func head(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// byName indexes a scrape's families by metric name, and their order.
func byName(text string) (map[string]family, []string) {
	m := map[string]family{}
	var order []string
	for _, f := range families(text) {
		k := f.name()
		if _, ok := m[k]; !ok {
			order = append(order, k)
		}
		m[k] = f
	}
	return m, order
}

// runLive compares against a live cluster. It changes between scrapes, so Go
// is scraped before and after Rust: a family counts as equal if Rust matches
// either Go scrape, as noise if the two Go scrapes differ too.
func runLive(args []string) int {
	got, extra := knownFlags(args, map[string]bool{"kubeconfig": false, "rounds": false, "rust": false, "go": false})
	kubeconfig := flagOr(got, "kubeconfig", "")
	if kubeconfig == "" {
		fatal("live needs --kubeconfig")
	}
	rounds, err := strconv.Atoi(flagOr(got, "rounds", "3"))
	if err != nil {
		fatal("--rounds: %v", err)
	}
	rust := flagOr(got, "rust", inRoot("target/debug/kube-state-metrics"))
	goBin := flagOr(got, "go", inRoot("target/ksm-go/kube-state-metrics"))

	logf := createLog(tempDir())
	var ps procs
	defer ps.stop()
	ports := map[string]int{}
	for _, im := range []struct{ name, bin string }{{"go", goBin}, {"rust", rust}} {
		ports[im.name] = freePort()
		ps.start(logf, nil, im.bin, append(ksmArgs(kubeconfig, ports[im.name], freePort()), extra...)...)
	}
	time.Sleep(8 * time.Second)
	worst := 0
	for round := range rounds {
		g1 := get(ports["go"], "/metrics", nil).body
		rs := get(ports["rust"], "/metrics", nil).body
		g2 := get(ports["go"], "/metrics", nil).body
		G1, orderG := byName(g1)
		R, orderR := byName(rs)
		G2, _ := byName(g2)
		keys := map[string]bool{}
		for k := range G1 {
			keys[k] = true
		}
		for k := range R {
			keys[k] = true
		}
		var equal int
		var noise, differ []string
		for _, k := range slices.Sorted(mapsKeys(keys)) {
			r, rok := R[k]
			a, aok := G1[k]
			b, bok := G2[k]
			switch {
			case rok == aok && (!rok || r.equal(a)), rok == bok && (!rok || r.equal(b)):
				equal++
			case aok != bok || (aok && !a.equal(b)):
				noise = append(noise, k)
			default:
				differ = append(differ, k)
			}
		}
		orderOK := slices.Equal(orderG, orderR)
		lines := 0
		for _, f := range R {
			lines += len(f.lines)
		}
		orderWord := "equal"
		if !orderOK {
			orderWord = "DIFFERS"
		}
		fmt.Printf("round %d: %d families equal, %d changed between Go scrapes (noise), %d differ; family order %s; %d lines\n",
			round+1, equal, len(noise), len(differ), orderWord, lines)
		for _, k := range differ[:min(5, len(differ))] {
			gl, rl := G1[k].lines, R[k].lines
			fmt.Printf("  differs: %s\n    go only: %q\n    rs only: %q\n", k, only(gl, rl, 3), only(rl, gl, 3))
		}
		for _, k := range noise[:min(5, len(noise))] {
			fmt.Printf("  noise: %s\n", k)
		}
		bad := len(differ)
		if !orderOK {
			bad++
		}
		worst = max(worst, bad)
		time.Sleep(5 * time.Second)
	}
	if worst > 0 {
		return 1
	}
	return 0
}

func mapsKeys(m map[string]bool) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}
