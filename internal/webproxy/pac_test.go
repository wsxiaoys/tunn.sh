package webproxy

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
)

func TestPACClassificationAndLeakFreeBody(t *testing.T) {
	t.Parallel()
	cfg := PACConfig{
		ProxyAddr: "127.0.0.1:22880",
	}

	body := BuildPAC(cfg)
	forbidden := regexp.MustCompile(`isInNet|dnsResolve|isResolvable|myIpAddress`)
	if match := forbidden.FindString(body); match != "" {
		t.Fatalf("generated PAC contains forbidden resolver call %q:\n%s", match, body)
	}
	if strings.Contains(body, "22879") {
		t.Fatalf("PAC must never reference panel port 22879:\n%s", body)
	}
	if !strings.Contains(body, "PROXY 127.0.0.1:22880") {
		t.Fatalf("PAC should route *.tunn to unified proxy 22880:\n%s", body)
	}
	if strings.Contains(body, "isLocalIPv4") {
		t.Fatalf("PAC must be *.tunn-only without local-IP/exit logic:\n%s", body)
	}

	const (
		direct = "DIRECT"
		proxy  = "PROXY 127.0.0.1:22880"
	)

	cases := []struct {
		host string
		want string
	}{
		// *.tunn routes to unified proxy (22880)
		{"gpu.tunn", proxy},
		{"my-box.tunn", proxy},
		{"a.b.tunn", proxy},
		{"GPU.TUNN", proxy},
		{"Box.Tunn", proxy},
		{"gpu.tunn.", proxy},
		{"GPU.TUNN.", proxy},

		// Everything else stays DIRECT
		{"", direct},
		{".tunn", direct},
		{".tunn.", direct},
		{"tunn", direct},
		{"evil-tunn", direct},
		{"my.tunn.example.com", direct},
		{"intranet", direct},
		{"localhost", direct},
		{"app.localhost", direct},
		{"foo.local", direct},
		{"127.0.0.1", direct},
		{"10.0.0.1", direct},
		{"1.1.1.1", direct},
		{"::1", direct},
		{"2001:4860:4860::8888", direct},
		{"example.com", direct},
		{"api.github.com", direct},
		{"tunn.sh", direct},
	}

	for _, tc := range cases {
		if got := ClassifyPACHost(cfg, tc.host); got != tc.want {
			t.Errorf("ClassifyPACHost(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}

	// If node is available in PATH, execute the generated JS FindProxyForURL
	// directly to prove JS and Go classifications match on every case.
	if nodeBin, err := exec.LookPath("node"); err == nil {
		hosts := make([]string, len(cases))
		for i, tc := range cases {
			hosts[i] = tc.host
		}
		hostsJSON, _ := json.Marshal(hosts)
		script := body + "\n" +
			"var hosts = " + string(hostsJSON) + ";\n" +
			"var out = hosts.map(function(h) { return FindProxyForURL('http://' + h + '/', h); });\n" +
			"process.stdout.write(JSON.stringify(out));\n"
		cmd := exec.Command(nodeBin, "-e", script)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("node eval PAC JS failed: %v", err)
		}
		var results []string
		if err := json.Unmarshal(out, &results); err != nil {
			t.Fatalf("decode node PAC results: %v (raw=%q)", err, string(out))
		}
		if len(results) != len(cases) {
			t.Fatalf("node PAC results len = %d, want %d", len(results), len(cases))
		}
		for i, tc := range cases {
			if results[i] != tc.want {
				t.Errorf("JS FindProxyForURL(%q) = %q, want %q", tc.host, results[i], tc.want)
			}
		}
	}
}

func TestHandlerDialNodeIndependentOfWebEnabled(t *testing.T) {
	t.Parallel()
	// Start an echo TCP server acting as the remote node's loopback service.
	nodeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen node service: %v", err)
	}
	defer nodeLn.Close()
	nodePort := nodeLn.Addr().(*net.TCPAddr).Port

	go func() {
		for {
			c, err := nodeLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	h, err := NewHandler(Config{
		Addr:              "127.0.0.1:22879",
		Dialer:            newFakeNodeDialer(nil),
		DialChannel:       loopbackDialChannel,
		KeepaliveInterval: -1,
	}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()

	conn, err := h.DialNode(context.Background(), "gpu", nodePort)
	if err != nil {
		t.Fatalf("DialNode while disabled failed: %v", err)
	}
	_, _ = io.WriteString(conn, "hello-node")
	got := make([]byte, len("hello-node"))
	_, err = io.ReadFull(conn, got)
	_ = conn.Close()
	if err != nil || string(got) != "hello-node" {
		t.Fatalf("DialNode echo = (%q, %v), want (hello-node, nil)", string(got), err)
	}

	// Invalid node names / ports are rejected.
	if _, err := h.DialNode(context.Background(), "a.b", nodePort); err == nil {
		t.Errorf("DialNode(a.b) succeeded, want invalid node name error")
	}
	if _, err := h.DialNode(context.Background(), "gpu", 0); err == nil {
		t.Errorf("DialNode(port=0) succeeded, want invalid port error")
	}

	// PAC always targets PACProxyAddr (22880) with *.tunn-only rules under concurrency.
	h.SetPACProxyAddr("127.0.0.1:22880")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, PACPath, nil))
	if !strings.Contains(rec.Body.String(), "PROXY 127.0.0.1:22880") || strings.Contains(rec.Body.String(), "isLocalIPv4") {
		t.Fatalf("PAC should be *.tunn-only targeting 22880, got:\n%s", rec.Body.String())
	}

	// Concurrent SetPACProxyAddr and GET /proxy.pac must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				h.SetPACProxyAddr("127.0.0.1:22880")
				r := httptest.NewRecorder()
				h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, PACPath, nil))
				if r.Code != http.StatusOK {
					t.Errorf("concurrent GET /proxy.pac status = %d", r.Code)
				}
			}
		}(i)
	}
	wg.Wait()
}
