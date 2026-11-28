package main

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"time"
)

// closedAfter sends a request and returns the seconds until the server closes
// the connection, counted from the send or, with firstResponse, from the end
// of the first response's headers. ok is false if it stays open for 10s.
func closedAfter(port int, send []byte, firstResponse bool) (float64, bool) {
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		fatal("%v", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write(send); err != nil {
		fatal("%v", err)
	}
	t := time.Now()
	buf := make([]byte, 65536)
	if firstResponse {
		var data []byte
		for !bytes.Contains(data, []byte("\r\n\r\n")) {
			n, err := c.Read(buf)
			if err != nil {
				fatal("no response: %v", err)
			}
			data = append(data, buf[:n]...)
		}
		t = time.Now()
	}
	for {
		_, err := c.Read(buf)
		if err == nil {
			continue
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return 0, false
		}
		return time.Since(t).Seconds(), true
	}
}

func runTimeouts() int {
	tmp := tempDir()
	logf := createLog(tmp)
	kc := filepath.Join(tmp, "kc.yaml")
	var ps procs
	defer ps.stop()
	startFake(&ps, logf, inRoot("testdata/fixtures"), kc)
	ports := map[string]int{}
	for _, im := range []struct{ name, bin string }{{"go", "target/ksm-go/kube-state-metrics"}, {"rust", "target/debug/kube-state-metrics"}} {
		ports[im.name] = freePort()
		a := append(ksmArgs(kc, ports[im.name], freePort()),
			"--server-read-header-timeout=1s", "--server-read-timeout=3s", "--server-idle-timeout=2s")
		ps.start(logf, os.Environ(), inRoot(im.bin), a...)
	}
	time.Sleep(3 * time.Second)
	ok := true
	for _, c := range []struct {
		label string
		send  string
		first bool
		want  float64
	}{
		{"stalled headers (read-header 1s)", "GET /healthz HTTP/1.1\r\nHost: x\r\n", false, 1.0},
		{"idle keep-alive (idle 2s)", "GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n", true, 2.0},
	} {
		got := map[string]string{}
		same := true
		for _, name := range []string{"go", "rust"} {
			s, closed := closedAfter(ports[name], []byte(c.send), c.first)
			got[name] = "open"
			if closed {
				got[name] = fmt.Sprintf("%.2fs", s)
			}
			same = same && closed && math.Abs(s-c.want) < 0.5
		}
		verdict := "ok"
		if !same {
			verdict = "DIFFERS"
		}
		fmt.Printf("  %s: go %s rust %s %s\n", c.label, got["go"], got["rust"], verdict)
		ok = ok && same
	}
	if ok {
		return 0
	}
	return 1
}
