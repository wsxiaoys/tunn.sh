package listener

import (
	"context"
	"net"
	"testing"
	"time"

	"tunn.sh/internal/x/link/internal/resume"
)

func TestClassifyRoute(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		pathKind string
		remote   net.Addr
		want     string
	}{
		{
			name:     "relay",
			pathKind: "relay",
			remote:   &net.UDPAddr{IP: net.ParseIP("198.51.100.10"), Port: 443},
			want:     "relay",
		},
		{
			name:     "peer-relay ignores LAN IP",
			pathKind: "peer-relay",
			remote:   &net.UDPAddr{IP: net.ParseIP("192.168.1.20"), Port: 41234},
			want:     "peer-relay",
		},
		{
			name:     "direct private IPv4",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("10.0.0.5"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct loopback IPv4",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct loopback IPv6",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("::1"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct link-local IPv6",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct IPv4-mapped private IPv6",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("::ffff:192.168.1.5"), Port: 51000},
			want:     "direct-lan",
		},
		{
			name:     "direct public IPv4",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("203.0.113.42"), Port: 51000},
			want:     "direct-wan",
		},
		{
			name:     "direct public IPv6",
			pathKind: "direct",
			remote:   &net.UDPAddr{IP: net.ParseIP("2001:db8::42"), Port: 51000},
			want:     "direct-wan",
		},
		{
			name:     "direct nil addr defaults to direct-wan",
			pathKind: "direct",
			remote:   nil,
			want:     "direct-wan",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyRoute(tc.pathKind, tc.remote); got != tc.want {
				t.Fatalf("ClassifyRoute(%q, %v) = %q, want %q", tc.pathKind, tc.remote, got, tc.want)
			}
		})
	}
}

func TestResumeVirtualConnRoutePropagationAndChange(t *testing.T) {
	t.Parallel()
	m := resume.NewManager(resume.ServerDefaults())
	defer m.Close()

	clientC1, serverC1 := net.Pipe()
	go func() {
		_ = m.Serve(WithRouteKind(serverC1, "relay"))
	}()

	dialed := false
	cl, err := resume.NewClient(func() (net.Conn, error) {
		if !dialed {
			dialed = true
			return clientC1, nil
		}
		return nil, net.ErrClosed
	}, resume.ClientDefaults())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer cl.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	go func() {
		_ = cl.Run(ctx)
	}()

	vc, err := m.Accept()
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	defer vc.Close()

	select {
	case <-cl.Ready():
	case <-ctx.Done():
		t.Fatal("timed out waiting for client ready")
	}

	if got := ConnRouteKind(vc); got != "relay" {
		t.Fatalf("initial ConnRouteKind(vc) = %q, want %q", got, "relay")
	}

	routeCh := make(chan string, 1)
	OnConnRouteChange(vc, func(route string) {
		routeCh <- route
	})
	defer OnConnRouteChange(vc, nil)

	// Swap client onto a direct-lan transport.
	clientC2, serverC2 := net.Pipe()
	go func() {
		_ = m.Serve(WithRouteKind(serverC2, "direct-lan"))
	}()
	if err := cl.SwapTransport(ctx, clientC2); err != nil {
		t.Fatalf("SwapTransport: %v", err)
	}

	select {
	case got := <-routeCh:
		if got != "direct-lan" {
			t.Fatalf("OnConnRouteChange got %q, want %q", got, "direct-lan")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for route change callback")
	}

	if got := ConnRouteKind(vc); got != "direct-lan" {
		t.Fatalf("updated ConnRouteKind(vc) = %q, want %q", got, "direct-lan")
	}
}
