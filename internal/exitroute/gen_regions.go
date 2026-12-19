//go:build ignore

package main

import (
	"bufio"
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"

	"tunn.sh/internal/exitroute"
)

func main() {
	codeFlag := flag.String("code", "", "numeric region code (decimal or 0x hex, non-zero uint16)")
	ipFile := flag.String("ip-file", "", "path to newline-separated IPv4/IPv6 CIDR list")
	domainFile := flag.String("domain-file", "", "path to newline-separated domain list")
	extraSuffix := flag.String("extra-suffix", "", "comma-separated extra domain suffixes to include")
	outPath := flag.String("out", "", "output path for gzip-compressed region data")
	flag.Parse()

	if *codeFlag == "" || *outPath == "" {
		log.Fatal("usage: gen_regions --code <uint16> [--ip-file <path>] [--domain-file <path>] [--extra-suffix <s1,s2>] --out <path>")
	}
	codeVal, err := strconv.ParseUint(*codeFlag, 0, 16)
	if err != nil || codeVal == 0 {
		log.Fatalf("invalid --code %q: must be non-zero uint16", *codeFlag)
	}

	var v4 []exitroute.IPv4Range
	var v6 []exitroute.IPv6Range
	if *ipFile != "" {
		v4, v6, err = loadIPs(*ipFile)
		if err != nil {
			log.Fatalf("load --ip-file: %v", err)
		}
	}

	var domains []string
	if *domainFile != "" || *extraSuffix != "" {
		domains, err = loadDomains(*domainFile, *extraSuffix)
		if err != nil {
			log.Fatalf("load domains: %v", err)
		}
	}

	v4 = exitroute.MergeIPv4Ranges(v4)
	v6 = exitroute.MergeIPv6Ranges(v6)

	bucket := exitroute.RegionBucket{
		Code:    uint16(codeVal),
		IPv4:    v4,
		IPv6:    v6,
		Domains: domains,
	}

	tmpPath := *outPath + ".tmp"
	f, err := os.Create(tmpPath)
	if err != nil {
		log.Fatalf("create temp output: %v", err)
	}
	if err := exitroute.EncodeRegionData(f, []exitroute.RegionBucket{bucket}); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		log.Fatalf("encode region data: %v", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		log.Fatalf("close temp output: %v", err)
	}
	if err := os.Rename(tmpPath, *outPath); err != nil {
		_ = os.Remove(tmpPath)
		log.Fatalf("rename output: %v", err)
	}

	fi, err := os.Stat(*outPath)
	if err != nil {
		log.Fatalf("stat output: %v", err)
	}
	fmt.Printf("wrote %s: code=0x%x v4=%d v6=%d domains=%d size=%d bytes\n",
		*outPath, uint16(codeVal), len(v4), len(v6), len(domains), fi.Size())
}

func loadIPs(path string) ([]exitroute.IPv4Range, []exitroute.IPv6Range, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	var v4 []exitroute.IPv4Range
	var v6 []exitroute.IPv6Range

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := stripComment(sc.Text())
		if line == "" {
			continue
		}
		if pfx, err := netip.ParsePrefix(line); err == nil {
			pfx = pfx.Masked()
			addr := pfx.Addr()
			bits := pfx.Bits()
			if addr.Is4In6() && bits >= 96 {
				addr = addr.Unmap()
				bits -= 96
			}
			if addr.Is4() {
				a4 := addr.As4()
				start := binary.BigEndian.Uint32(a4[:])
				var hostMask uint32
				if bits < 32 {
					hostMask = ^uint32(0) >> uint(bits)
				}
				v4 = append(v4, exitroute.IPv4Range{Start: start, End: start | hostMask})
			} else if addr.Is6() {
				start := addr.As16()
				end := ipv6Broadcast(start, bits)
				v6 = append(v6, exitroute.IPv6Range{Start: start, End: end})
			}
			continue
		}
		if addr, err := netip.ParseAddr(line); err == nil {
			addr = addr.Unmap()
			if addr.Is4() {
				a4 := addr.As4()
				v := binary.BigEndian.Uint32(a4[:])
				v4 = append(v4, exitroute.IPv4Range{Start: v, End: v})
			} else if addr.Is6() {
				a6 := addr.As16()
				v6 = append(v6, exitroute.IPv6Range{Start: a6, End: a6})
			}
		}
	}
	return v4, v6, sc.Err()
}

func ipv6Broadcast(start [16]byte, bits int) [16]byte {
	end := start
	if bits >= 128 {
		return end
	}
	if bits < 0 {
		bits = 0
	}
	fullBytes := bits / 8
	remBits := bits % 8
	if remBits != 0 {
		end[fullBytes] |= byte(0xff >> uint(remBits))
		fullBytes++
	}
	for i := fullBytes; i < 16; i++ {
		end[i] = 0xff
	}
	return end
}

func loadDomains(path, extraSuffix string) ([]string, error) {
	domSet := make(map[string]struct{})

	if extraSuffix != "" {
		for _, raw := range strings.Split(extraSuffix, ",") {
			if d := cleanDomain(raw); d != "" {
				domSet[d] = struct{}{}
			}
		}
	}

	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()

		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := stripComment(sc.Text())
			if line == "" {
				continue
			}
			// Drop any trailing @attribute tokens.
			if fields := strings.Fields(line); len(fields) > 0 {
				line = fields[0]
			}
			lower := strings.ToLower(line)
			if strings.HasPrefix(lower, "regexp:") || strings.HasPrefix(lower, "keyword:") {
				continue
			}
			if strings.HasPrefix(lower, "domain:") {
				line = line[len("domain:"):]
			} else if strings.HasPrefix(lower, "full:") {
				line = line[len("full:"):]
			}
			if d := cleanDomain(line); d != "" {
				domSet[d] = struct{}{}
			}
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}

	// Prune subdomains whose parent suffix is already present in the set.
	out := make([]string, 0, len(domSet))
	for d := range domSet {
		if hasParentInSet(d, domSet) {
			continue
		}
		out = append(out, d)
	}
	sort.Strings(out)
	return out, nil
}

func hasParentInSet(d string, set map[string]struct{}) bool {
	cur := d
	for {
		dot := strings.IndexByte(cur, '.')
		if dot < 0 || dot+1 >= len(cur) {
			return false
		}
		cur = cur[dot+1:]
		if _, ok := set[cur]; ok {
			return true
		}
	}
}

func cleanDomain(s string) string {
	s = strings.Trim(strings.ToLower(strings.TrimSpace(s)), ".")
	if s == "" || strings.ContainsAny(s, " \t:/") {
		return ""
	}
	return s
}

func stripComment(s string) string {
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
