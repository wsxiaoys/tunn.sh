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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/exit"
)

func TestPACClassificationAndLeakFreeBody(t *testing.T) {
	cfg := PACConfig{
		WebAddr:    "127.0.0.1:22879",
		ExitAddr:   "127.0.0.1:22880",
		ExitActive: true,
	}

	body := BuildPAC(cfg)
	forbidden := regexp.MustCompile(`isInNet|dnsResolve|isResolvable|myIpAddress`)
	if match := forbidden.FindString(body); match != "" {
		t.Fatalf("generated Exit PAC contains forbidden resolver call %q:\n%s", match, body)
	}
	if !strings.Contains(body, "PROXY 127.0.0.1:22879") {
		t.Fatalf("Exit PAC missing webproxy address:\n%s", body)
	}
	if !strings.Contains(body, "PROXY 127.0.0.1:22880") {
		t.Fatalf("Exit PAC missing exit proxy address:\n%s", body)
	}

	plainBody := BuildPAC(PACConfig{
		WebAddr:    "127.0.0.1:22879",
		ExitAddr:   "127.0.0.1:22880",
		ExitActive: false,
	})
	if match := forbidden.FindString(plainBody); match != "" {
		t.Fatalf("generated plain PAC contains forbidden resolver call %q:\n%s", match, plainBody)
	}
	if strings.Contains(plainBody, "22880") {
		t.Fatalf("plain PAC should not reference exit proxy 22880:\n%s", plainBody)
	}

	const (
		direct = "DIRECT"
		web    = "PROXY 127.0.0.1:22879"
		exitP  = "PROXY 127.0.0.1:22880"
	)

	cases := []struct {
		host string
		want string
	}{
		// Plain hostnames (no dot, no colon)
		{"intranet", direct},
		{"mybox", direct},
		{"printer", direct},

		// localhost, *.localhost, *.local
		{"localhost", direct},
		{"LOCALHOST.", direct},
		{"app.localhost", direct},
		{"a.b.localhost", direct},
		{"foo.local", direct},
		{"printer.LOCAL.", direct},

		// IPv4 local literals: 0/8, loopback, RFC1918, link-local, CGNAT
		{"0.0.0.0", direct},
		{"127.0.0.1", direct},
		{"127.255.255.254", direct},
		{"10.0.0.1", direct},
		{"10.255.255.255", direct},
		{"172.16.0.1", direct},
		{"172.31.255.254", direct},
		{"192.168.0.1", direct},
		{"192.168.255.254", direct},
		{"169.254.0.1", direct},
		{"169.254.169.254", direct},
		{"100.64.0.1", direct},
		{"100.127.255.254", direct},

		// IPv6 local literals (bare and bracketed): loopback, unspecified, link-local fe80::/10, ULA fc00::/7, 4-in-6 local
		{"::1", direct},
		{"[::1]", direct},
		{"::", direct},
		{"[::]", direct},
		{"0:0:0:0:0:0:0:1", direct},
		{"fe80::1", direct},
		{"[fe80::1]", direct},
		{"[febf::1]", direct},
		{"fe80::1%eth0", direct},
		{"[fe80::1%en0]", direct},
		{"fc00::1", direct},
		{"[fc00::1]", direct},
		{"fd12:3456:789a::1", direct},
		{"[fd12:3456:789a::1]", direct},
		{"::ffff:127.0.0.1", direct},
		{"[::ffff:192.168.1.1]", direct},

		// Public IPv4 & IPv6 literals
		{"1.1.1.1", exitP},
		{"8.8.8.8", exitP},
		{"100.63.255.255", exitP},
		{"100.128.0.1", exitP},
		{"172.15.255.255", exitP},
		{"172.32.0.1", exitP},
		{"2001:4860:4860::8888", exitP},
		{"[2606:4700:4700::1111]", exitP},
		{"::ffff:1.1.1.1", exitP},

		// *.tunn routes to webproxy (22879) for Host-header rewrite
		{"gpu.tunn", web},
		{"my-box.tunn", web},
		{"GPU.TUNN.", web},

		// Public domains route to exit proxy (22880)
		{"example.com", exitP},
		{"api.github.com", exitP},
		{"sub.example.org.", exitP},
	}

	for _, tc := range cases {
		if got := ClassifyPACHost(cfg, tc.host); got != tc.want {
			t.Errorf("ClassifyPACHost(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}

	// Plain mode (ExitActive=false) routes only *.tunn to webproxy and everything else DIRECT.
	plainCfg := PACConfig{WebAddr: "127.0.0.1:22879", ExitAddr: "127.0.0.1:22880", ExitActive: false}
	if got := ClassifyPACHost(plainCfg, "gpu.tunn"); got != web {
		t.Errorf("plain ClassifyPACHost(gpu.tunn) = %q, want %q", got, web)
	}
	if got := ClassifyPACHost(plainCfg, "example.com"); got != direct {
		t.Errorf("plain ClassifyPACHost(example.com) = %q, want %q", got, direct)
	}

	// If node is available in PATH, execute the generated JS FindProxyForURL
	// directly to prove JS and Go classifications match on every single case.
	if nodeBin, err := exec.LookPath("node"); err == nil {
		hosts := make([]string, len(cases))
		for i, tc := range cases {
			hosts[i] = tc.host
		}
		hostsJSON, _ := json.Marshal(hosts)
		script := body + "\n" +
			"function shExpMatch(s, p) { return new RegExp('^' + p.replace(/\\./g, '\\\\.').replace(/\\*/g, '.*') + '$').test(s); }\n" +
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

func TestHandlerDialNodeIndependentOfEnabledAndPACToggle(t *testing.T) {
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
		Addr:  "127.0.0.1:22879",
		spawn: (&fakeSpawner{}).spawn,
	}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()

	// Disable HTTP browser proxy forwarding: DialNode MUST still work.
	h.SetEnabled(false)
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

	// PAC reflects both Enabled() and SetExitPAC() safely under concurrency.
	h.SetExitPAC("127.0.0.1:22880")
	// While disabled, served PAC stays plain (no 22880).
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, PACPath, nil))
	if strings.Contains(rec.Body.String(), "22880") {
		t.Fatalf("PAC while disabled should be plain, got:\n%s", rec.Body.String())
	}

	// Enable browser proxy -> served PAC includes exit proxy.
	h.SetEnabled(true)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, PACPath, nil))
	if !strings.Contains(rec2.Body.String(), "PROXY 127.0.0.1:22880") {
		t.Fatalf("PAC while enabled+exit should include 22880, got:\n%s", rec2.Body.String())
	}

	// Concurrent toggling and GET /proxy.pac must be race-free.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if (id+j)%2 == 0 {
					h.SetExitPAC("127.0.0.1:22880")
				} else {
					h.SetExitPAC("")
				}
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

// TestMixedProxyRoutesTunnThroughWebProxyDialNode proves end-to-end over
// loopback that an HTTP proxy request for <node>.tunn:<port> sent to the 22880
// MixedServer reaches the webproxy node pool via injected Handler.DialNode
// (even while browser proxy is disabled and no exit node is selected), while
// public hosts route through exit.Client.
func TestMixedProxyRoutesTunnThroughWebProxyDialNode(t *testing.T) {
	// Start an HTTP server representing a service on a remote room node's loopback.
	nodeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "from-node-pool")
	}))
	defer nodeSrv.Close()
	nodePort := nodeSrv.Listener.Addr().(*net.TCPAddr).Port

	h, err := NewHandler(Config{
		Addr:  "127.0.0.1:22879",
		spawn: (&fakeSpawner{}).spawn,
	}, nil)
	if err != nil {
		t.Fatalf("NewHandler: %v", err)
	}
	defer h.Close()
	// Browser proxy disabled: DialNode must still work for 22880.
	h.SetEnabled(false)

	exitClient := exit.NewClient(exit.ClientConfig{})
	defer exitClient.Close()

	mixed, err := exit.NewMixedServer(exit.MixedConfig{
		Addr:   "127.0.0.1:0",
		Client: exitClient,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			return h.DialNode(ctx, node, int(port))
		},
	})
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := mixed.Listen()
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- mixed.Serve(ln) }()
	t.Cleanup(func() {
		_ = mixed.Close()
		<-done
	})

	// 1. *.tunn:<port> over HTTP proxy on 22880 succeeds via Handler.DialNode.
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial mixed proxy: %v", err)
	}
	portStr := strconv.Itoa(nodePort)
	_, _ = io.WriteString(conn, "GET http://gpu.tunn:"+portStr+"/ HTTP/1.1\r\nHost: gpu.tunn:"+portStr+"\r\nConnection: close\r\n\r\n")
	raw, _ := io.ReadAll(conn)
	_ = conn.Close()
	if !strings.Contains(string(raw), "200 OK") || !strings.Contains(string(raw), "from-node-pool") {
		t.Fatalf("mixed proxy *.tunn response = %q, want 200 OK + from-node-pool", string(raw))
	}

	// 2. Public host fails cleanly with 502 since no exit node is selected.
	conn2, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial mixed proxy: %v", err)
	}
	_, _ = io.WriteString(conn2, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	raw2, _ := io.ReadAll(conn2)
	_ = conn2.Close()
	if !strings.Contains(string(raw2), "502 Bad Gateway") {
		t.Fatalf("mixed proxy public host without exit = %q, want 502", string(raw2))
	}
}
