package portmap

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	upnpServiceWANIP2  = "urn:schemas-upnp-org:service:WANIPConnection:2"
	upnpServiceWANIP1  = "urn:schemas-upnp-org:service:WANIPConnection:1"
	upnpServiceWANPPP1 = "urn:schemas-upnp-org:service:WANPPPConnection:1"

	upnpDeviceIGD2 = "urn:schemas-upnp-org:device:InternetGatewayDevice:2"
	upnpDeviceIGD1 = "urn:schemas-upnp-org:device:InternetGatewayDevice:1"

	upnpMaxXMLBytes    = 256 << 10 // 256 KiB cap on device description & SOAP responses
	upnpDescription    = "tunn.sh"
	upnpErrOnlyPerm    = 725 // OnlyPermanentLeasesSupported
	upnpSSDPMaxWait    = 900 * time.Millisecond
	upnpMaxLocations   = 8
)

var (
	errUPnPUnsafeURL = errors.New("portmap: upnp url failed gateway/lan security check")
	errUPnPNoIGD     = errors.New("portmap: no upnp igd service found")
)

type upnpServiceEndpoint struct {
	controlURL  string
	serviceType string
	responder   netip.Addr
}

// validateUPnPURL enforces the SSRF security invariant: only plain HTTP URLs
// pointing to a literal IPv4 address matching either the discovered default
// gateway OR a private/link-local LAN IP matching the SSDP responder are
// allowed. Arbitrary public IPs, DNS hostnames, and non-HTTP schemes are
// rejected.
func validateUPnPURL(rawURL string, gateway, responder netip.Addr) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errUPnPUnsafeURL, err)
	}
	if !strings.EqualFold(u.Scheme, "http") {
		return nil, fmt.Errorf("%w: scheme %q", errUPnPUnsafeURL, u.Scheme)
	}
	host := u.Hostname()
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return nil, fmt.Errorf("%w: non-literal host %q", errUPnPUnsafeURL, host)
	}
	ip = ip.Unmap()
	if !ip.Is4() {
		return nil, fmt.Errorf("%w: non-ipv4 host %s", errUPnPUnsafeURL, ip)
	}
	gw := gateway.Unmap()
	resp := responder.Unmap()
	if gw.IsValid() && ip == gw {
		return u, nil
	}
	if resp.IsValid() && ip == resp && (ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		return u, nil
	}
	return nil, fmt.Errorf("%w: host %s does not match gateway %s or lan responder %s", errUPnPUnsafeURL, ip, gw, resp)
}

func (c *Client) upnpHTTPClient() *http.Client {
	if c.cfg.httpClient != nil {
		return c.cfg.httpClient
	}
	return &http.Client{
		// Refuse all redirects so a malicious router cannot redirect a
		// validated LAN URL to an arbitrary host.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("portmap: upnp redirects disabled")
		},
	}
}

type ssdpHit struct {
	location  string
	responder netip.Addr
}

func (c *Client) discoverSSDP(ctx context.Context, gw, localIP netip.Addr) ([]ssdpHit, error) {
	var laddr *net.UDPAddr
	if localIP.IsValid() && localIP.Is4() && !c.cfg.ssdpAddr.IsValid() {
		laddr = &net.UDPAddr{IP: localIP.AsSlice(), Port: 0}
	}
	conn, err := net.ListenUDP("udp4", laddr)
	if err != nil {
		// Fall back to wildcard bind if binding localIP fails.
		conn, err = net.ListenUDP("udp4", nil)
		if err != nil {
			return nil, err
		}
	}
	defer conn.Close()

	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.SetReadDeadline(time.Now())
	})
	defer stopCancel()

	target, custom := c.ssdpTarget()
	dst := net.UDPAddrFromAddrPort(target)

	targets := []string{upnpDeviceIGD2, upnpDeviceIGD1}
	for _, st := range targets {
		msg := fmt.Sprintf("M-SEARCH * HTTP/1.1\r\nHOST: %s\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: %s\r\n\r\n", target.String(), st)
		_, _ = conn.WriteToUDP([]byte(msg), dst)
	}
	if !custom && gw.IsValid() && gw.Is4() {
		// Some consumer routers drop multicast SSDP under Wi-Fi client
		// isolation but still respond to unicast M-SEARCH on gateway:1900.
		uniDst := &net.UDPAddr{IP: gw.AsSlice(), Port: ssdpPort}
		msg := fmt.Sprintf("M-SEARCH * HTTP/1.1\r\nHOST: %s:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: %s\r\n\r\n", gw.String(), upnpDeviceIGD1)
		_, _ = conn.WriteToUDP([]byte(msg), uniDst)
	}

	deadline := time.Now().Add(upnpSSDPMaxWait)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(deadline) {
		deadline = ctxDL
	}
	_ = conn.SetReadDeadline(deadline)

	seen := make(map[string]struct{})
	var hits []ssdpHit
	buf := make([]byte, 4096)

	for len(hits) < upnpMaxLocations {
		n, raddr, err := conn.ReadFromUDP(buf)
		if err != nil {
			break
		}
		loc := parseSSDPLocation(buf[:n])
		if loc == "" {
			continue
		}
		if _, dup := seen[loc]; dup {
			continue
		}
		seen[loc] = struct{}{}
		responder := raddr.AddrPort().Addr().Unmap()
		if _, err := validateUPnPURL(loc, gw, responder); err != nil {
			continue
		}
		hits = append(hits, ssdpHit{location: loc, responder: responder})
		// Once we have a valid gateway hit, tighten the read deadline briefly
		// so we don't stall waiting for the full MX window if IGDv2/v1 already
		// answered.
		if len(hits) == 1 {
			short := time.Now().Add(150 * time.Millisecond)
			if short.Before(deadline) {
				deadline = short
				_ = conn.SetReadDeadline(deadline)
			}
		}
	}
	if len(hits) == 0 {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errUPnPNoIGD
	}
	return hits, nil
}

func parseSSDPLocation(pkt []byte) string {
	sc := bufio.NewScanner(bytes.NewReader(pkt))
	first := true
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if first {
			first = false
			if !strings.HasPrefix(line, "HTTP/1.") || !strings.Contains(line, " 200 ") {
				return ""
			}
			continue
		}
		if line == "" {
			break
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "LOCATION") {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

type upnpRootDesc struct {
	URLBase string         `xml:"URLBase"`
	Device  upnpDeviceDesc `xml:"device"`
}

type upnpDeviceDesc struct {
	DeviceType string            `xml:"deviceType"`
	Services   []upnpServiceDesc `xml:"serviceList>service"`
	Devices    []upnpDeviceDesc  `xml:"deviceList>device"`
}

type upnpServiceDesc struct {
	ServiceType string `xml:"serviceType"`
	ControlURL  string `xml:"controlURL"`
}

func parseUPnPControlURL(xmlData []byte, descURL *url.URL, gw, responder netip.Addr) (upnpServiceEndpoint, error) {
	var root upnpRootDesc
	if err := xml.Unmarshal(xmlData, &root); err != nil {
		return upnpServiceEndpoint{}, err
	}
	baseURL := descURL
	if base := strings.TrimSpace(root.URLBase); base != "" {
		if bu, err := validateUPnPURL(base, gw, responder); err == nil {
			baseURL = bu
		}
	}

	var found map[string]string
	var walk func(d upnpDeviceDesc)
	walk = func(d upnpDeviceDesc) {
		for _, s := range d.Services {
			st := strings.TrimSpace(s.ServiceType)
			cu := strings.TrimSpace(s.ControlURL)
			if cu == "" {
				continue
			}
			switch st {
			case upnpServiceWANIP2, upnpServiceWANIP1, upnpServiceWANPPP1:
				if found == nil {
					found = make(map[string]string)
				}
				if _, exists := found[st]; !exists {
					found[st] = cu
				}
			}
		}
		for _, child := range d.Devices {
			walk(child)
		}
	}
	walk(root.Device)

	for _, st := range []string{upnpServiceWANIP2, upnpServiceWANIP1, upnpServiceWANPPP1} {
		rawCtrl, ok := found[st]
		if !ok {
			continue
		}
		ref, err := url.Parse(rawCtrl)
		if err != nil {
			continue
		}
		resolved := baseURL.ResolveReference(ref)
		if _, err := validateUPnPURL(resolved.String(), gw, responder); err != nil {
			return upnpServiceEndpoint{}, err
		}
		return upnpServiceEndpoint{
			controlURL:  resolved.String(),
			serviceType: st,
			responder:   responder,
		}, nil
	}
	return upnpServiceEndpoint{}, errUPnPNoIGD
}

func (c *Client) fetchUPnPService(ctx context.Context, hit ssdpHit, gw netip.Addr) (upnpServiceEndpoint, error) {
	descURL, err := validateUPnPURL(hit.location, gw, hit.responder)
	if err != nil {
		return upnpServiceEndpoint{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, descURL.String(), nil)
	if err != nil {
		return upnpServiceEndpoint{}, err
	}
	resp, err := c.upnpHTTPClient().Do(req)
	if err != nil {
		return upnpServiceEndpoint{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return upnpServiceEndpoint{}, fmt.Errorf("portmap: upnp desc http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, upnpMaxXMLBytes))
	if err != nil {
		return upnpServiceEndpoint{}, err
	}
	return parseUPnPControlURL(body, descURL, gw, hit.responder)
}

func (c *Client) mapUPnP(ctx context.Context, gw, localIP netip.Addr) (Mapping, upnpServiceEndpoint, error) {
	hits, err := c.discoverSSDP(ctx, gw, localIP)
	if err != nil {
		return Mapping{}, upnpServiceEndpoint{}, err
	}
	var lastErr error
	for _, hit := range hits {
		svc, err := c.fetchUPnPService(ctx, hit, gw)
		if err != nil {
			lastErr = err
			continue
		}
		m, err := c.mapUPnPService(ctx, gw, localIP, svc)
		if err != nil {
			lastErr = err
			continue
		}
		return m, svc, nil
	}
	if lastErr == nil {
		lastErr = errUPnPNoIGD
	}
	return Mapping{}, upnpServiceEndpoint{}, lastErr
}

func (c *Client) mapUPnPService(ctx context.Context, gw, localIP netip.Addr, svc upnpServiceEndpoint) (Mapping, error) {
	if _, err := validateUPnPURL(svc.controlURL, gw, svc.responder); err != nil {
		return Mapping{}, err
	}
	extIP, err := c.upnpGetExternalIP(ctx, svc)
	if err != nil {
		return Mapping{}, err
	}
	if !isPublicIPv4(extIP) {
		return Mapping{}, errors.New("portmap: upnp returned non-public external address")
	}

	leaseSec := uint32(max(1, int64(c.cfg.Lifetime/time.Second)))
	err = c.upnpAddPortMapping(ctx, svc, localIP, c.cfg.Port, c.cfg.Port, leaseSec)
	if err != nil {
		// Some UPnP v1 routers only accept permanent leases (error 725).
		var soapErr *upnpSOAPError
		if errors.As(err, &soapErr) && soapErr.Code == upnpErrOnlyPerm {
			err = c.upnpAddPortMapping(ctx, svc, localIP, c.cfg.Port, c.cfg.Port, 0)
		}
		if err != nil {
			return Mapping{}, err
		}
	}
	return Mapping{
		External: netip.AddrPortFrom(extIP, c.cfg.Port),
		Internal: c.cfg.Port,
		Lifetime: c.cfg.Lifetime,
		Protocol: ProtocolUPnP,
	}, nil
}

func (c *Client) deleteUPnP(ctx context.Context, gw netip.Addr, svc upnpServiceEndpoint, extPort uint16) error {
	if _, err := validateUPnPURL(svc.controlURL, gw, svc.responder); err != nil {
		return err
	}
	body := fmt.Sprintf(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:DeletePortMapping xmlns:u="%s">
      <NewRemoteHost></NewRemoteHost>
      <NewExternalPort>%d</NewExternalPort>
      <NewProtocol>UDP</NewProtocol>
    </u:DeletePortMapping>
  </s:Body>
</s:Envelope>`, svc.serviceType, extPort)
	_, err := c.upnpSOAPCall(ctx, svc, "DeletePortMapping", body)
	return err
}

func (c *Client) upnpGetExternalIP(ctx context.Context, svc upnpServiceEndpoint) (netip.Addr, error) {
	body := fmt.Sprintf(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetExternalIPAddress xmlns:u="%s"/>
  </s:Body>
</s:Envelope>`, svc.serviceType)
	respBody, err := c.upnpSOAPCall(ctx, svc, "GetExternalIPAddress", body)
	if err != nil {
		return netip.Addr{}, err
	}
	ipStr := extractXMLElementText(respBody, "NewExternalIPAddress")
	if ipStr == "" {
		return netip.Addr{}, errors.New("portmap: upnp missing NewExternalIPAddress")
	}
	ip, err := netip.ParseAddr(strings.TrimSpace(ipStr))
	if err != nil {
		return netip.Addr{}, err
	}
	return ip.Unmap(), nil
}

func (c *Client) upnpAddPortMapping(ctx context.Context, svc upnpServiceEndpoint, localIP netip.Addr, intPort, extPort uint16, leaseSec uint32) error {
	body := fmt.Sprintf(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:AddPortMapping xmlns:u="%s">
      <NewRemoteHost></NewRemoteHost>
      <NewExternalPort>%d</NewExternalPort>
      <NewProtocol>UDP</NewProtocol>
      <NewInternalPort>%d</NewInternalPort>
      <NewInternalClient>%s</NewInternalClient>
      <NewEnabled>1</NewEnabled>
      <NewPortMappingDescription>%s</NewPortMappingDescription>
      <NewLeaseDuration>%d</NewLeaseDuration>
    </u:AddPortMapping>
  </s:Body>
</s:Envelope>`, svc.serviceType, extPort, intPort, localIP.String(), upnpDescription, leaseSec)
	_, err := c.upnpSOAPCall(ctx, svc, "AddPortMapping", body)
	return err
}

type upnpSOAPError struct {
	Status int
	Code   int
}

func (e *upnpSOAPError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("portmap: upnp soap error %d (http %d)", e.Code, e.Status)
	}
	return fmt.Sprintf("portmap: upnp soap http %d", e.Status)
}

func (c *Client) upnpSOAPCall(ctx context.Context, svc upnpServiceEndpoint, action, xmlBody string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, svc.controlURL, strings.NewReader(xmlBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", fmt.Sprintf(`"%s#%s"`, svc.serviceType, action))

	resp, err := c.upnpHTTPClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, upnpMaxXMLBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		code, _ := strconv.Atoi(strings.TrimSpace(extractXMLElementText(data, "errorCode")))
		return nil, &upnpSOAPError{Status: resp.StatusCode, Code: code}
	}
	return data, nil
}

// extractXMLElementText scans an XML document with encoding/xml and returns
// the text content of the first element whose local name matches want.
func extractXMLElementText(data []byte, want string) string {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != want {
			continue
		}
		var text string
		if err := dec.DecodeElement(&text, &se); err != nil {
			return ""
		}
		return strings.TrimSpace(text)
	}
}
