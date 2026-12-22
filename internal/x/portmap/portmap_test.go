package portmap

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func waitForMapping(t *testing.T, ch <-chan Mapping, wantValid bool) Mapping {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case m := <-ch:
			if m.Valid() == wantValid {
				return m
			}
		case <-deadline:
			t.Fatalf("timed out waiting for mapping (wantValid=%v)", wantValid)
		}
	}
}

func startMockUDP(t *testing.T, handler func(conn *net.UDPConn, raddr *net.UDPAddr, pkt []byte)) netip.AddrPort {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, raddr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			pkt := make([]byte, n)
			copy(pkt, buf[:n])
			handler(conn, raddr, pkt)
		}
	}()
	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})
	return conn.LocalAddr().(*net.UDPAddr).AddrPort()
}

func buildPCPMapResponse(req []byte, resultCode uint8, lifetime uint32, extPort uint16, extIP netip.Addr) []byte {
	resp := make([]byte, 60)
	resp[0] = pcpVersion
	resp[1] = pcpResponseBit | pcpOpcodeMap
	resp[3] = resultCode
	binary.BigEndian.PutUint32(resp[4:8], lifetime)
	binary.BigEndian.PutUint32(resp[8:12], 12345) // epoch
	if len(req) >= 60 {
		copy(resp[24:36], req[24:36]) // nonce
		resp[36] = req[36]           // proto
		copy(resp[40:42], req[40:42])
	}
	binary.BigEndian.PutUint16(resp[42:44], extPort)
	ext16 := extIP.Unmap().As16()
	copy(resp[44:60], ext16[:])
	return resp
}

func TestPCPSuccessRenewAndDelete(t *testing.T) {
	t.Parallel()
	extIP := netip.MustParseAddr("198.51.100.42")
	var (
		mu          sync.Mutex
		firstNonce  [12]byte
		mapCount    int
		deleteCount int
		nonceMatch  = true
	)
	deletedCh := make(chan struct{}, 1)

	srvAddr := startMockUDP(t, func(conn *net.UDPConn, raddr *net.UDPAddr, pkt []byte) {
		if len(pkt) < 60 || pkt[0] != pcpVersion || pkt[1] != pcpOpcodeMap {
			return
		}
		lifetime := binary.BigEndian.Uint32(pkt[4:8])
		var nonce [12]byte
		copy(nonce[:], pkt[24:36])

		mu.Lock()
		if mapCount == 0 && deleteCount == 0 {
			firstNonce = nonce
		} else if nonce != firstNonce {
			nonceMatch = false
		}
		if lifetime == 0 {
			deleteCount++
			mu.Unlock()
			resp := buildPCPMapResponse(pkt, pcpResultSuccess, 0, 0, netip.IPv4Unspecified())
			_, _ = conn.WriteToUDP(resp, raddr)
			select {
			case deletedCh <- struct{}{}:
			default:
			}
			return
		}
		mapCount++
		port := uint16(45000)
		if mapCount >= 2 {
			port = 45001
		}
		mu.Unlock()
		resp := buildPCPMapResponse(pkt, pcpResultSuccess, 2, port, extIP)
		_, _ = conn.WriteToUDP(resp, raddr)
	})

	changes := make(chan Mapping, 8)
	c := New(Config{
		Port:         51820,
		Lifetime:     20 * time.Minute,
		ProbeTimeout: 2 * time.Second,
		OnChange:     func(m Mapping) { changes <- m },
		LookupGateway: func() (netip.Addr, netip.Addr, bool) {
			return netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1"), true
		},
		pcpAddr:  srvAddr,
		minRenew: 30 * time.Millisecond,
		maxRenew: 60 * time.Millisecond,
	})
	c.Start(context.Background())

	m1 := waitForMapping(t, changes, true)
	if m1.Protocol != ProtocolPCP || m1.External != netip.MustParseAddrPort("198.51.100.42:45000") || m1.Internal != 51820 {
		t.Fatalf("first mapping = %+v, want PCP 198.51.100.42:45000 internal 51820", m1)
	}

	// Wait for automatic renewal (external port bumps to 45001).
	m2 := waitForMapping(t, changes, true)
	if m2.External.Port() != 45001 {
		t.Fatalf("renewed mapping = %+v, want port 45001", m2)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-deletedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected PCP delete request on Close")
	}

	mu.Lock()
	defer mu.Unlock()
	if !nonceMatch {
		t.Error("PCP nonce changed across renew/delete")
	}
	if deleteCount < 1 {
		t.Errorf("deleteCount = %d, want >= 1", deleteCount)
	}
}

func TestPCPVersionMismatchFallsBackToNATPMP(t *testing.T) {
	t.Parallel()
	extIP := netip.MustParseAddr("203.0.113.77")
	var (
		pcpReqs    atomic.Int32
		natpmpExt  atomic.Int32
		natpmpMap  atomic.Int32
		natpmpDel  atomic.Int32
		deletedCh  = make(chan struct{}, 1)
	)

	srvAddr := startMockUDP(t, func(conn *net.UDPConn, raddr *net.UDPAddr, pkt []byte) {
		if len(pkt) < 2 {
			return
		}
		// PCP v2 request -> reply with NAT-PMP v0 UNSUPP_VERSION.
		if pkt[0] == pcpVersion {
			pcpReqs.Add(1)
			resp := make([]byte, 8)
			resp[0] = 0 // NAT-PMP v0
			resp[1] = 0x80 | pkt[1]
			binary.BigEndian.PutUint16(resp[2:4], 1) // UNSUPP_VERSION
			_, _ = conn.WriteToUDP(resp, raddr)
			return
		}
		if pkt[0] == natpmpVersion {
			switch pkt[1] {
			case natpmpOpExternalAddr:
				natpmpExt.Add(1)
				resp := make([]byte, 12)
				resp[0] = natpmpVersion
				resp[1] = natpmpRespBit | natpmpOpExternalAddr
				a4 := extIP.As4()
				copy(resp[8:12], a4[:])
				_, _ = conn.WriteToUDP(resp, raddr)
			case natpmpOpMapUDP:
				if len(pkt) < 12 {
					return
				}
				intPort := binary.BigEndian.Uint16(pkt[4:6])
				lifetime := binary.BigEndian.Uint32(pkt[8:12])
				resp := make([]byte, 16)
				resp[0] = natpmpVersion
				resp[1] = natpmpRespBit | natpmpOpMapUDP
				binary.BigEndian.PutUint16(resp[8:10], intPort)
				if lifetime == 0 {
					natpmpDel.Add(1)
					_, _ = conn.WriteToUDP(resp, raddr)
					select {
					case deletedCh <- struct{}{}:
					default:
					}
					return
				}
				natpmpMap.Add(1)
				binary.BigEndian.PutUint16(resp[10:12], 54321)
				binary.BigEndian.PutUint32(resp[12:16], 1200)
				_, _ = conn.WriteToUDP(resp, raddr)
			}
		}
	})

	changes := make(chan Mapping, 4)
	c := New(Config{
		Port:         51821,
		ProbeTimeout: 2 * time.Second,
		OnChange:     func(m Mapping) { changes <- m },
		LookupGateway: func() (netip.Addr, netip.Addr, bool) {
			return netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1"), true
		},
		pcpAddr: srvAddr,
	})
	c.Start(context.Background())

	m := waitForMapping(t, changes, true)
	if m.Protocol != ProtocolNATPMP || m.External != netip.MustParseAddrPort("203.0.113.77:54321") {
		t.Fatalf("mapping = %+v, want nat-pmp 203.0.113.77:54321", m)
	}
	if pcpReqs.Load() == 0 || natpmpExt.Load() == 0 || natpmpMap.Load() == 0 {
		t.Fatalf("counts pcp=%d ext=%d map=%d, all must be >0", pcpReqs.Load(), natpmpExt.Load(), natpmpMap.Load())
	}

	_ = c.Close()
	select {
	case <-deletedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected NAT-PMP delete on Close")
	}
	if natpmpDel.Load() < 1 {
		t.Fatalf("natpmpDel = %d, want >= 1", natpmpDel.Load())
	}
}

func TestNATPMPErrorAndNonPublicIPRejected(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		extCode uint16
		extIP   netip.Addr
	}{
		{name: "error_code", extCode: 3, extIP: netip.MustParseAddr("203.0.113.1")},
		{name: "rfc1918", extCode: 0, extIP: netip.MustParseAddr("192.168.1.50")},
		{name: "cgnat", extCode: 0, extIP: netip.MustParseAddr("100.64.10.20")},
		{name: "loopback", extCode: 0, extIP: netip.MustParseAddr("127.0.0.1")},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mapCalled atomic.Int32
			srvAddr := startMockUDP(t, func(conn *net.UDPConn, raddr *net.UDPAddr, pkt []byte) {
				if len(pkt) < 2 {
					return
				}
				if pkt[0] == pcpVersion {
					resp := make([]byte, 8)
					resp[0] = 0
					resp[1] = 0x80 | pkt[1]
					binary.BigEndian.PutUint16(resp[2:4], 1)
					_, _ = conn.WriteToUDP(resp, raddr)
					return
				}
				if pkt[0] == natpmpVersion && pkt[1] == natpmpOpExternalAddr {
					resp := make([]byte, 12)
					resp[0] = natpmpVersion
					resp[1] = natpmpRespBit | natpmpOpExternalAddr
					binary.BigEndian.PutUint16(resp[2:4], tc.extCode)
					a4 := tc.extIP.As4()
					copy(resp[8:12], a4[:])
					_, _ = conn.WriteToUDP(resp, raddr)
				} else if pkt[0] == natpmpVersion && pkt[1] == natpmpOpMapUDP {
					mapCalled.Add(1)
				}
			})

			c := New(Config{
				Port: 51822,
				LookupGateway: func() (netip.Addr, netip.Addr, bool) {
					return netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1"), true
				},
				pcpAddr: srvAddr,
			})
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := c.mapNATPMP(ctx, netip.MustParseAddr("127.0.0.1"), netip.AddrPort{})
			if err == nil {
				t.Fatal("expected error for invalid/non-public NAT-PMP response, got nil")
			}
			if mapCalled.Load() != 0 {
				t.Fatalf("MapUDP was called %d times despite rejected external IP/error", mapCalled.Load())
			}
		})
	}
}

func TestUPnPIGDv1AndV2AndDelete(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		descXML        string
		wantService    string
		permLeaseOnly  bool
	}{
		{
			name:        "v2_preferred_over_v1",
			wantService: upnpServiceWANIP2,
			descXML: `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:2</deviceType>
    <deviceList>
      <device>
        <deviceType>urn:schemas-upnp-org:device:WANDevice:2</deviceType>
        <deviceList>
          <device>
            <deviceType>urn:schemas-upnp-org:device:WANConnectionDevice:2</deviceType>
            <serviceList>
              <service>
                <serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType>
                <controlURL>/ctl/v1</controlURL>
              </service>
              <service>
                <serviceType>urn:schemas-upnp-org:service:WANIPConnection:2</serviceType>
                <controlURL>/ctl/v2</controlURL>
              </service>
            </serviceList>
          </device>
        </deviceList>
      </device>
    </deviceList>
  </device>
</root>`,
		},
		{
			name:          "v1_ppp_and_725_permanent_lease_fallback",
			wantService:   upnpServiceWANPPP1,
			permLeaseOnly: true,
			descXML: `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <device>
    <deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:1</deviceType>
    <serviceList>
      <service>
        <serviceType>urn:schemas-upnp-org:service:WANPPPConnection:1</serviceType>
        <controlURL>/ctl/ppp1</controlURL>
      </service>
    </serviceList>
  </device>
</root>`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu         sync.Mutex
				actions    []string
				addLeases  []string
				gotService string
				deletedCh  = make(chan struct{}, 1)
			)

			httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/desc.xml" {
					w.Header().Set("Content-Type", "text/xml")
					_, _ = io.WriteString(w, tc.descXML)
					return
				}
				bodyBytes, _ := io.ReadAll(r.Body)
				body := string(bodyBytes)
				soapAction := strings.Trim(r.Header.Get("SOAPAction"), `"`)
				svc, action, _ := strings.Cut(soapAction, "#")

				mu.Lock()
				gotService = svc
				actions = append(actions, action)
				mu.Unlock()

				switch action {
				case "GetExternalIPAddress":
					_, _ = io.WriteString(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:GetExternalIPAddressResponse><NewExternalIPAddress>198.51.100.99</NewExternalIPAddress></u:GetExternalIPAddressResponse></s:Body></s:Envelope>`)
				case "AddPortMapping":
					lease := extractXMLElementText(bodyBytes, "NewLeaseDuration")
					mu.Lock()
					addLeases = append(addLeases, lease)
					mu.Unlock()
					if tc.permLeaseOnly && lease != "0" {
						w.WriteHeader(http.StatusInternalServerError)
						_, _ = io.WriteString(w, `<s:Fault><detail><UPnPError><errorCode>725</errorCode></UPnPError></detail></s:Fault>`)
						return
					}
					if !strings.Contains(body, "<NewProtocol>UDP</NewProtocol>") || !strings.Contains(body, "<NewPortMappingDescription>tunn.sh</NewPortMappingDescription>") {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.WriteHeader(http.StatusOK)
				case "DeletePortMapping":
					w.WriteHeader(http.StatusOK)
					select {
					case deletedCh <- struct{}{}:
					default:
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer httpSrv.Close()

			// Silent UDP server for PCP/NAT-PMP so probe falls through to UPnP.
			silentPCP := startMockUDP(t, func(*net.UDPConn, *net.UDPAddr, []byte) {})
			ssdpAddr := startMockUDP(t, func(conn *net.UDPConn, raddr *net.UDPAddr, pkt []byte) {
				if !strings.HasPrefix(string(pkt), "M-SEARCH ") {
					return
				}
				resp := fmt.Sprintf("HTTP/1.1 200 OK\r\nLOCATION: %s/desc.xml\r\nST: %s\r\n\r\n", httpSrv.URL, upnpDeviceIGD1)
				_, _ = conn.WriteToUDP([]byte(resp), raddr)
			})

			changes := make(chan Mapping, 4)
			c := New(Config{
				Port:         51823,
				ProbeTimeout: 3 * time.Second,
				OnChange:     func(m Mapping) { changes <- m },
				LookupGateway: func() (netip.Addr, netip.Addr, bool) {
					return netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1"), true
				},
				pcpAddr:  silentPCP,
				ssdpAddr: ssdpAddr,
			})
			c.Start(context.Background())

			m := waitForMapping(t, changes, true)
			if m.Protocol != ProtocolUPnP || m.External != netip.MustParseAddrPort("198.51.100.99:51823") {
				t.Fatalf("mapping = %+v, want upnp 198.51.100.99:51823", m)
			}

			_ = c.Close()
			select {
			case <-deletedCh:
			case <-time.After(2 * time.Second):
				t.Fatal("expected DeletePortMapping on Close")
			}

			mu.Lock()
			defer mu.Unlock()
			if gotService != tc.wantService {
				t.Errorf("service = %q, want %q", gotService, tc.wantService)
			}
			if tc.permLeaseOnly && (len(addLeases) < 2 || addLeases[1] != "0") {
				t.Errorf("addLeases = %v, expected retry with lease 0 after 725", addLeases)
			}
		})
	}
}

func TestValidateUPnPURLSSRFGuard(t *testing.T) {
	t.Parallel()
	gw := netip.MustParseAddr("192.168.1.1")
	respLAN := netip.MustParseAddr("192.168.1.254")
	respLL := netip.MustParseAddr("169.254.10.1")
	respIMDS := netip.MustParseAddr("169.254.169.254")
	respPub := netip.MustParseAddr("203.0.113.5")

	cases := []struct {
		name      string
		rawURL    string
		gateway   netip.Addr
		responder netip.Addr
		wantOK    bool
	}{
		{"matches_gateway", "http://192.168.1.1:5000/desc.xml", gw, gw, true},
		{"matches_private_responder", "http://192.168.1.254:5000/ctl", gw, respLAN, true},
		{"allow_link_local_when_gateway", "http://169.254.10.1:5000/ctl", respLL, respLL, true},
		{"reject_link_local_non_gateway_responder", "http://169.254.10.1:5000/ctl", gw, respLL, false},
		{"reject_imds_non_gateway", "http://169.254.169.254/latest/meta-data/", gw, respIMDS, false},
		{"reject_public_ip", "http://1.1.1.1/evil", gw, gw, false},
		{"reject_public_matching_responder", "http://203.0.113.5:5000/ctl", gw, respPub, false},
		{"reject_unrelated_private_ip", "http://192.168.1.99:5000/ctl", gw, respLAN, false},
		{"reject_dns_hostname", "http://router.local:5000/desc.xml", gw, gw, false},
		{"reject_https_scheme", "https://192.168.1.1/desc.xml", gw, gw, false},
		{"reject_file_scheme", "file:///etc/passwd", gw, gw, false},
		{"reject_ipv6", "http://[fe80::1]:5000/desc.xml", gw, gw, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := validateUPnPURL(tc.rawURL, tc.gateway, tc.responder)
			if tc.wantOK && err != nil {
				t.Fatalf("validateUPnPURL(%q) = %v, want nil", tc.rawURL, err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("validateUPnPURL(%q) = nil, want error", tc.rawURL)
			}
		})
	}
}

func TestUPnPRejectsEvilControlURLAndPrivateExternalIP(t *testing.T) {
	t.Parallel()

	t.Run("evil_control_url_rejected", func(t *testing.T) {
		t.Parallel()
		evilXML := `<?xml version="1.0"?>
<root><device><serviceList><service>
  <serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType>
  <controlURL>http://198.51.100.1:80/steal</controlURL>
</service></serviceList></device></root>`
		descURL, _ := url.Parse("http://192.168.1.1:5000/desc.xml")
		_, err := parseUPnPControlURL([]byte(evilXML), descURL, netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("192.168.1.1"))
		if err == nil {
			t.Fatal("expected SSRF error for external controlURL, got nil")
		}
	})

	t.Run("private_external_ip_skips_add_port_mapping", func(t *testing.T) {
		t.Parallel()
		var addCalled atomic.Int32
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.Header.Get("SOAPAction"), "GetExternalIPAddress") {
				_, _ = io.WriteString(w, `<NewExternalIPAddress>100.64.5.1</NewExternalIPAddress>`)
				return
			}
			addCalled.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer httpSrv.Close()

		c := New(Config{Port: 51824})
		svc := upnpServiceEndpoint{
			controlURL:  httpSrv.URL + "/ctl",
			serviceType: upnpServiceWANIP1,
			responder:   netip.MustParseAddr("127.0.0.1"),
		}
		_, err := c.mapUPnPService(context.Background(), netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1"), svc)
		if err == nil {
			t.Fatal("expected error for CGNAT external IP, got nil")
		}
		if addCalled.Load() != 0 {
			t.Fatalf("AddPortMapping called %d times despite CGNAT external IP", addCalled.Load())
		}
	})
}

func TestIsPublicIPv4(t *testing.T) {
	t.Parallel()
	cases := []struct {
		ip   string
		want bool
	}{
		{"198.51.100.1", true},
		{"203.0.113.50", true},
		{"8.8.8.8", true},
		{"10.0.0.1", false},
		{"172.16.0.1", false},
		{"192.168.1.1", false},
		{"100.64.0.1", false},
		{"100.127.255.254", false},
		{"127.0.0.1", false},
		{"169.254.1.1", false},
		{"0.0.0.0", false},
		{"224.0.0.1", false},
		{"240.0.0.1", false},
		{"2001:db8::1", false},
	}
	for _, tc := range cases {
		got := isPublicIPv4(netip.MustParseAddr(tc.ip))
		if got != tc.want {
			t.Errorf("isPublicIPv4(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

func TestNetworkChangedDropsStaleAndReprobes(t *testing.T) {
	t.Parallel()
	var currentExt atomic.Value
	currentExt.Store(netip.MustParseAddr("198.51.100.10"))

	srvAddr := startMockUDP(t, func(conn *net.UDPConn, raddr *net.UDPAddr, pkt []byte) {
		if len(pkt) < 60 || pkt[0] != pcpVersion || pkt[1] != pcpOpcodeMap {
			return
		}
		if binary.BigEndian.Uint32(pkt[4:8]) == 0 {
			return
		}
		ip := currentExt.Load().(netip.Addr)
		resp := buildPCPMapResponse(pkt, pcpResultSuccess, 600, 46000, ip)
		_, _ = conn.WriteToUDP(resp, raddr)
	})

	changes := make(chan Mapping, 8)
	c := New(Config{
		Port:         51825,
		ProbeTimeout: 2 * time.Second,
		OnChange:     func(m Mapping) { changes <- m },
		LookupGateway: func() (netip.Addr, netip.Addr, bool) {
			return netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1"), true
		},
		pcpAddr: srvAddr,
	})
	c.Start(context.Background())
	defer c.Close()

	m1 := waitForMapping(t, changes, true)
	if m1.External.Addr() != netip.MustParseAddr("198.51.100.10") {
		t.Fatalf("m1 = %+v, want 198.51.100.10", m1)
	}

	currentExt.Store(netip.MustParseAddr("203.0.113.20"))
	c.NetworkChanged()

	// First event: stale mapping cleared immediately.
	cleared := waitForMapping(t, changes, false)
	if cleared.Valid() {
		t.Fatalf("expected cleared mapping, got %+v", cleared)
	}
	// Second event: new mapping acquired.
	m2 := waitForMapping(t, changes, true)
	if m2.External.Addr() != netip.MustParseAddr("203.0.113.20") {
		t.Fatalf("m2 = %+v, want 203.0.113.20", m2)
	}
}

func TestQuietFailureWhenUnsupported(t *testing.T) {
	t.Parallel()
	var logBuf bytes.Buffer
	silent := startMockUDP(t, func(*net.UDPConn, *net.UDPAddr, []byte) {})
	c := New(Config{
		Port:         51826,
		ProbeTimeout: 300 * time.Millisecond,
		Log:          &logBuf,
		LookupGateway: func() (netip.Addr, netip.Addr, bool) {
			return netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1"), true
		},
		pcpAddr:  silent,
		ssdpAddr: silent,
	})
	c.Start(context.Background())
	time.Sleep(400 * time.Millisecond)
	if _, ok := c.Mapping(); ok {
		t.Fatal("expected no mapping on silent router")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if logBuf.Len() != 0 {
		t.Errorf("expected quiet failure with no log spam, got %q", logBuf.String())
	}
}

func TestPCPNonPublicExternalTriggersBestEffortDelete(t *testing.T) {
	t.Parallel()
	cgnatIP := netip.MustParseAddr("100.64.20.5")
	var (
		mu         sync.Mutex
		firstNonce [12]byte
		delNonce   [12]byte
		deletedCh  = make(chan struct{}, 1)
	)

	srvAddr := startMockUDP(t, func(conn *net.UDPConn, raddr *net.UDPAddr, pkt []byte) {
		if len(pkt) < 60 || pkt[0] != pcpVersion || pkt[1] != pcpOpcodeMap {
			return
		}
		lifetime := binary.BigEndian.Uint32(pkt[4:8])
		mu.Lock()
		if lifetime == 0 {
			copy(delNonce[:], pkt[24:36])
			mu.Unlock()
			resp := buildPCPMapResponse(pkt, pcpResultSuccess, 0, 0, netip.IPv4Unspecified())
			_, _ = conn.WriteToUDP(resp, raddr)
			select {
			case deletedCh <- struct{}{}:
			default:
			}
			return
		}
		copy(firstNonce[:], pkt[24:36])
		mu.Unlock()
		resp := buildPCPMapResponse(pkt, pcpResultSuccess, 600, 45100, cgnatIP)
		_, _ = conn.WriteToUDP(resp, raddr)
	})

	c := New(Config{
		Port:          51827,
		deleteTimeout: 500 * time.Millisecond,
		pcpAddr:       srvAddr,
	})
	var nonce [12]byte
	nonce[0] = 0xab
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	m, err := c.mapPCP(ctx, netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1"), nonce, netip.AddrPort{})
	if err == nil || m.Valid() {
		t.Fatalf("mapPCP = (%+v, %v), want non-public error and invalid mapping", m, err)
	}
	select {
	case <-deletedCh:
	case <-time.After(time.Second):
		t.Fatal("expected best-effort PCP delete after non-public external IP")
	}
	mu.Lock()
	defer mu.Unlock()
	if delNonce != firstNonce {
		t.Fatalf("delete nonce %x != initial nonce %x", delNonce, firstNonce)
	}
}

func TestZeroLifetimeRejectedPCPAndNATPMP(t *testing.T) {
	t.Parallel()

	t.Run("pcp_zero_lifetime", func(t *testing.T) {
		t.Parallel()
		var nonce [12]byte
		nonce[0] = 0x42
		req := encodePCPMapRequest(netip.MustParseAddr("192.168.1.10"), 51828, 51828, netip.Addr{}, 1200, nonce)
		resp := buildPCPMapResponse(req, pcpResultSuccess, 0, 51828, netip.MustParseAddr("198.51.100.10"))
		if _, err := decodePCPMapResponse(resp, nonce, 51828); err == nil {
			t.Fatal("expected error for PCP lifetimeSec == 0, got nil")
		}
	})

	t.Run("natpmp_zero_lifetime", func(t *testing.T) {
		t.Parallel()
		resp := make([]byte, natpmpMapRespLen)
		resp[0] = natpmpVersion
		resp[1] = natpmpRespBit | natpmpOpMapUDP
		binary.BigEndian.PutUint16(resp[8:10], 51828)
		binary.BigEndian.PutUint16(resp[10:12], 51828)
		binary.BigEndian.PutUint32(resp[12:16], 0)
		if _, _, err := decodeNATPMPMapUDPResponse(resp, 51828); err == nil {
			t.Fatal("expected error for NAT-PMP lifetimeSec == 0, got nil")
		}
	})
}

func TestStartAfterCloseIsNoOp(t *testing.T) {
	t.Parallel()
	var lookups atomic.Int32
	c := New(Config{
		Port: 51829,
		LookupGateway: func() (netip.Addr, netip.Addr, bool) {
			lookups.Add(1)
			return netip.Addr{}, netip.Addr{}, false
		},
	})
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	c.Start(context.Background())
	time.Sleep(50 * time.Millisecond)
	if lookups.Load() != 0 {
		t.Fatalf("LookupGateway called %d times after Close, want 0", lookups.Load())
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
