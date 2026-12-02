// Command gzip-levels times Go's gzip writers on a captured /metrics body:
// klauspost/compress (what kube-state-metrics uses since 7a5a08d0, at its
// default level as gzip.NewWriter gives it) and compress/gzip, both through a
// 64 KiB buffered writer as the metrics handler writes. The Rust side is
// crates/ksm/examples/gzip_levels.rs.
//
// Usage: go run . [-levels 1,2,...] [-std=false] BODY [ROUNDS]
// (-levels: the klauspost levels, default 1-9; -std=false leaves out
// compress/gzip and the defaults)
package main

import (
	"bufio"
	stdgzip "compress/gzip"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/gzip"
)

type counter int

func (c *counter) Write(p []byte) (int, error) { *c += counter(len(p)); return len(p), nil }

func main() {
	levelList := flag.String("levels", "1,2,3,4,5,6,7,8,9", "klauspost levels to time")
	std := flag.Bool("std", true, "also time compress/gzip and both defaults")
	flag.Parse()
	if flag.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: gzip-levels [-levels 1,2,...] [-std=false] BODY [ROUNDS]")
		os.Exit(2)
	}
	body, err := os.ReadFile(flag.Arg(0))
	if err != nil {
		panic(err)
	}
	rounds := 5
	if flag.NArg() > 1 {
		if rounds, err = strconv.Atoi(flag.Arg(1)); err != nil {
			panic(err)
		}
	}
	var levels []int
	for _, l := range strings.Split(*levelList, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(l))
		if err != nil {
			panic(err)
		}
		levels = append(levels, n)
	}
	type writer interface {
		io.WriteCloser
		Reset(io.Writer)
	}
	type testCase struct {
		name  string
		level string
		w     writer
	}
	var cases []testCase
	if *std {
		cases = append(cases,
			testCase{"klauspost (Go KSM main)", "default", gzip.NewWriter(nil)},
			testCase{"compress/gzip (Go KSM 46cd52ff)", "default", stdgzip.NewWriter(nil)})
	}
	for _, l := range levels {
		w, err := gzip.NewWriterLevel(nil, l)
		if err != nil {
			panic(err)
		}
		cases = append(cases, testCase{"klauspost", strconv.Itoa(l), w})
	}
	for l := 1; *std && l <= 9; l++ {
		w, err := stdgzip.NewWriterLevel(nil, l)
		if err != nil {
			panic(err)
		}
		cases = append(cases, testCase{"compress/gzip", strconv.Itoa(l), w})
	}
	for _, c := range cases {
		best := time.Duration(1<<63 - 1)
		var size counter
		for range rounds {
			size = 0
			start := time.Now()
			c.w.Reset(&size)
			bw := bufio.NewWriterSize(c.w, 64<<10)
			// The handler writes one family of one object at a time; 4 KiB
			// pieces are in the same range.
			for p := body; len(p) > 0; {
				n := min(len(p), 4096)
				if _, err := bw.Write(p[:n]); err != nil {
					panic(err)
				}
				p = p[n:]
			}
			if err := bw.Flush(); err != nil {
				panic(err)
			}
			if err := c.w.Close(); err != nil {
				panic(err)
			}
			best = min(best, time.Since(start))
		}
		fmt.Printf("| %s | %s | %.2f | %.2f%% | %.0f | %.0f |\n", c.name, c.level, float64(size)/1e6,
			100*float64(size)/float64(len(body)), best.Seconds()*1e3, float64(len(body))/1e6/best.Seconds())
	}
}
