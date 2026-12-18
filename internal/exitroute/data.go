package exitroute

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	regionMagic   = "TXRT"
	regionVersion = uint8(1)

	maxBuckets     = 1024
	maxV4Ranges    = 1 << 20
	maxV6Ranges    = 1 << 20
	maxDomainBytes = 16 << 20
)

//go:embed regions.bin.gz
var embeddedRegionsGZ []byte

var (
	embeddedOnce   sync.Once
	embeddedData   *RegionData
	embeddedErr    error
	embeddedIsLoad atomic.Bool
)

func loadEmbedded() (*RegionData, error) {
	embeddedOnce.Do(func() {
		embeddedData, embeddedErr = DecodeRegionData(bytes.NewReader(embeddedRegionsGZ))
		embeddedIsLoad.Store(true)
	})
	return embeddedData, embeddedErr
}

// embeddedLoaded reports whether the embedded region database has been
// decompressed and decoded.
func embeddedLoaded() bool {
	return embeddedIsLoad.Load()
}

// IPv4Range is an inclusive range of IPv4 addresses in big-endian uint32 form.
type IPv4Range struct {
	Start uint32
	End   uint32
}

// IPv6Range is an inclusive range of IPv6 addresses in big-endian 16-byte form.
type IPv6Range struct {
	Start [16]byte
	End   [16]byte
}

// RegionBucket holds the IP ranges and domain suffixes for a single numeric region code.
type RegionBucket struct {
	Code    uint16
	IPv4    []IPv4Range
	IPv6    []IPv6Range
	Domains []string
}

// regionBucket stores a single region's lookup tables in a compact, GC-friendly
// layout: sorted IP range slices plus a single newline-delimited sorted domain
// blob indexed by uint32 offsets (zero per-domain heap allocations or pointers).
type regionBucket struct {
	v4            []IPv4Range
	v6            []IPv6Range
	domainBlob    string
	domainOffsets []uint32
}

func (b *regionBucket) domainAt(i int) string {
	start := b.domainOffsets[i]
	var end uint32
	if i+1 < len(b.domainOffsets) {
		end = b.domainOffsets[i+1] - 1
	} else {
		end = uint32(len(b.domainBlob))
	}
	return b.domainBlob[start:end]
}

func (b *regionBucket) hasDomain(target string) bool {
	lo, hi := 0, len(b.domainOffsets)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if b.domainAt(mid) < target {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < len(b.domainOffsets) && b.domainAt(lo) == target
}

// RegionData holds decoded region buckets for fast IP and domain lookups.
type RegionData struct {
	buckets map[uint16]*regionBucket
}

// BucketStats returns the entry counts for the given region code.
func (d *RegionData) BucketStats(code uint16) (v4Count, v6Count, domainCount int, ok bool) {
	if d == nil {
		return 0, 0, 0, false
	}
	b, ok := d.buckets[code]
	if !ok {
		return 0, 0, 0, false
	}
	return len(b.v4), len(b.v6), len(b.domainOffsets), true
}

// MergeIPv4Ranges returns a sorted slice of disjoint, non-adjacent inclusive IPv4 ranges.
func MergeIPv4Ranges(ranges []IPv4Range) []IPv4Range {
	if len(ranges) == 0 {
		return nil
	}
	cp := make([]IPv4Range, len(ranges))
	for i, r := range ranges {
		if r.Start > r.End {
			r.Start, r.End = r.End, r.Start
		}
		cp[i] = r
	}
	sort.Slice(cp, func(i, j int) bool {
		if cp[i].Start != cp[j].Start {
			return cp[i].Start < cp[j].Start
		}
		return cp[i].End < cp[j].End
	})
	out := cp[:1]
	for _, r := range cp[1:] {
		cur := &out[len(out)-1]
		if r.Start <= cur.End || (cur.End < math.MaxUint32 && r.Start == cur.End+1) {
			if r.End > cur.End {
				cur.End = r.End
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func cmpIPv6(a, b [16]byte) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func ipv6Next(a [16]byte) ([16]byte, bool) {
	for i := len(a) - 1; i >= 0; i-- {
		a[i]++
		if a[i] != 0 {
			return a, true
		}
	}
	return [16]byte{}, false
}

// MergeIPv6Ranges returns a sorted slice of disjoint, non-adjacent inclusive IPv6 ranges.
func MergeIPv6Ranges(ranges []IPv6Range) []IPv6Range {
	if len(ranges) == 0 {
		return nil
	}
	cp := make([]IPv6Range, len(ranges))
	for i, r := range ranges {
		if cmpIPv6(r.Start, r.End) > 0 {
			r.Start, r.End = r.End, r.Start
		}
		cp[i] = r
	}
	sort.Slice(cp, func(i, j int) bool {
		if c := cmpIPv6(cp[i].Start, cp[j].Start); c != 0 {
			return c < 0
		}
		return cmpIPv6(cp[i].End, cp[j].End) < 0
	})
	out := cp[:1]
	for _, r := range cp[1:] {
		cur := &out[len(out)-1]
		adjacent := false
		if next, ok := ipv6Next(cur.End); ok && r.Start == next {
			adjacent = true
		}
		if cmpIPv6(r.Start, cur.End) <= 0 || adjacent {
			if cmpIPv6(r.End, cur.End) > 0 {
				cur.End = r.End
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

// EncodeRegionData writes buckets in the gzip-compressed TXRT v1 binary format.
func EncodeRegionData(w io.Writer, buckets []RegionBucket) error {
	if len(buckets) > maxBuckets {
		return fmt.Errorf("exitroute: too many buckets: %d (max %d)", len(buckets), maxBuckets)
	}
	seenCodes := make(map[uint16]struct{}, len(buckets))
	for _, b := range buckets {
		if b.Code == 0 {
			return errors.New("exitroute: bucket code must be non-zero")
		}
		if _, dup := seenCodes[b.Code]; dup {
			return fmt.Errorf("exitroute: duplicate bucket code %d", b.Code)
		}
		seenCodes[b.Code] = struct{}{}
	}

	gz, err := gzip.NewWriterLevel(w, gzip.BestCompression)
	if err != nil {
		return err
	}

	var hdr [7]byte
	copy(hdr[0:4], regionMagic)
	hdr[4] = regionVersion
	binary.BigEndian.PutUint16(hdr[5:7], uint16(len(buckets)))
	if _, err := gz.Write(hdr[:]); err != nil {
		_ = gz.Close()
		return err
	}

	var u16 [2]byte
	var u32 [4]byte
	var v4Pair [8]byte

	for _, b := range buckets {
		binary.BigEndian.PutUint16(u16[:], b.Code)
		if _, err := gz.Write(u16[:]); err != nil {
			_ = gz.Close()
			return err
		}

		v4 := MergeIPv4Ranges(b.IPv4)
		if len(v4) > maxV4Ranges {
			_ = gz.Close()
			return fmt.Errorf("exitroute: too many IPv4 ranges: %d (max %d)", len(v4), maxV4Ranges)
		}
		binary.BigEndian.PutUint32(u32[:], uint32(len(v4)))
		if _, err := gz.Write(u32[:]); err != nil {
			_ = gz.Close()
			return err
		}
		for _, r := range v4 {
			binary.BigEndian.PutUint32(v4Pair[0:4], r.Start)
			binary.BigEndian.PutUint32(v4Pair[4:8], r.End)
			if _, err := gz.Write(v4Pair[:]); err != nil {
				_ = gz.Close()
				return err
			}
		}

		v6 := MergeIPv6Ranges(b.IPv6)
		if len(v6) > maxV6Ranges {
			_ = gz.Close()
			return fmt.Errorf("exitroute: too many IPv6 ranges: %d (max %d)", len(v6), maxV6Ranges)
		}
		binary.BigEndian.PutUint32(u32[:], uint32(len(v6)))
		if _, err := gz.Write(u32[:]); err != nil {
			_ = gz.Close()
			return err
		}
		for _, r := range v6 {
			if _, err := gz.Write(r.Start[:]); err != nil {
				_ = gz.Close()
				return err
			}
			if _, err := gz.Write(r.End[:]); err != nil {
				_ = gz.Close()
				return err
			}
		}

		domSet := make(map[string]struct{}, len(b.Domains))
		for _, d := range b.Domains {
			d = strings.Trim(strings.ToLower(strings.TrimSpace(d)), ".")
			if d != "" {
				domSet[d] = struct{}{}
			}
		}
		domList := make([]string, 0, len(domSet))
		for d := range domSet {
			domList = append(domList, d)
		}
		sort.Strings(domList)
		domBytes := []byte(strings.Join(domList, "\n"))
		if len(domBytes) > maxDomainBytes {
			_ = gz.Close()
			return fmt.Errorf("exitroute: domain table too large: %d bytes (max %d)", len(domBytes), maxDomainBytes)
		}

		binary.BigEndian.PutUint32(u32[:], uint32(len(domBytes)))
		if _, err := gz.Write(u32[:]); err != nil {
			_ = gz.Close()
			return err
		}
		if len(domBytes) > 0 {
			if _, err := gz.Write(domBytes); err != nil {
				_ = gz.Close()
				return err
			}
		}
	}

	return gz.Close()
}

// DecodeRegionData reads a gzip-compressed TXRT v1 stream into a RegionData table.
func DecodeRegionData(r io.Reader) (*RegionData, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("exitroute: gzip open: %w", err)
	}
	defer gz.Close()

	var hdr [7]byte
	if _, err := io.ReadFull(gz, hdr[:]); err != nil {
		return nil, fmt.Errorf("exitroute: read header: %w", err)
	}
	if string(hdr[0:4]) != regionMagic {
		return nil, errors.New("exitroute: invalid magic")
	}
	if hdr[4] != regionVersion {
		return nil, fmt.Errorf("exitroute: unsupported version %d", hdr[4])
	}
	bucketCount := int(binary.BigEndian.Uint16(hdr[5:7]))
	if bucketCount > maxBuckets {
		return nil, fmt.Errorf("exitroute: bucket count %d exceeds limit %d", bucketCount, maxBuckets)
	}
	buckets := make(map[uint16]*regionBucket, bucketCount)

	var u16 [2]byte
	var u32 [4]byte

	for i := 0; i < bucketCount; i++ {
		if _, err := io.ReadFull(gz, u16[:]); err != nil {
			return nil, fmt.Errorf("exitroute: read bucket code: %w", err)
		}
		code := binary.BigEndian.Uint16(u16[:])
		if code == 0 {
			return nil, errors.New("exitroute: bucket code must be non-zero")
		}
		if _, dup := buckets[code]; dup {
			return nil, fmt.Errorf("exitroute: duplicate bucket code %d", code)
		}

		if _, err := io.ReadFull(gz, u32[:]); err != nil {
			return nil, fmt.Errorf("exitroute: read v4 count: %w", err)
		}
		v4CountU32 := binary.BigEndian.Uint32(u32[:])
		if v4CountU32 > maxV4Ranges {
			return nil, fmt.Errorf("exitroute: v4 range count %d exceeds limit %d", v4CountU32, maxV4Ranges)
		}
		v4Count := int(v4CountU32)
		var v4 []IPv4Range
		if v4Count > 0 {
			v4Buf := make([]byte, v4Count*8)
			if _, err := io.ReadFull(gz, v4Buf); err != nil {
				return nil, fmt.Errorf("exitroute: read v4 ranges: %w", err)
			}
			v4 = make([]IPv4Range, v4Count)
			for j := 0; j < v4Count; j++ {
				off := j * 8
				start := binary.BigEndian.Uint32(v4Buf[off : off+4])
				end := binary.BigEndian.Uint32(v4Buf[off+4 : off+8])
				if start > end {
					return nil, fmt.Errorf("exitroute: invalid v4 range [%d, %d]", start, end)
				}
				if j > 0 && v4[j-1].End >= start {
					return nil, fmt.Errorf("exitroute: unsorted or overlapping v4 ranges at index %d", j)
				}
				v4[j] = IPv4Range{Start: start, End: end}
			}
		}

		if _, err := io.ReadFull(gz, u32[:]); err != nil {
			return nil, fmt.Errorf("exitroute: read v6 count: %w", err)
		}
		v6CountU32 := binary.BigEndian.Uint32(u32[:])
		if v6CountU32 > maxV6Ranges {
			return nil, fmt.Errorf("exitroute: v6 range count %d exceeds limit %d", v6CountU32, maxV6Ranges)
		}
		v6Count := int(v6CountU32)
		var v6 []IPv6Range
		if v6Count > 0 {
			v6Buf := make([]byte, v6Count*32)
			if _, err := io.ReadFull(gz, v6Buf); err != nil {
				return nil, fmt.Errorf("exitroute: read v6 ranges: %w", err)
			}
			v6 = make([]IPv6Range, v6Count)
			for j := 0; j < v6Count; j++ {
				off := j * 32
				copy(v6[j].Start[:], v6Buf[off:off+16])
				copy(v6[j].End[:], v6Buf[off+16:off+32])
				if cmpIPv6(v6[j].Start, v6[j].End) > 0 {
					return nil, fmt.Errorf("exitroute: invalid v6 range at index %d", j)
				}
				if j > 0 && cmpIPv6(v6[j-1].End, v6[j].Start) >= 0 {
					return nil, fmt.Errorf("exitroute: unsorted or overlapping v6 ranges at index %d", j)
				}
			}
		}

		if _, err := io.ReadFull(gz, u32[:]); err != nil {
			return nil, fmt.Errorf("exitroute: read domain length: %w", err)
		}
		domLenU32 := binary.BigEndian.Uint32(u32[:])
		if domLenU32 > maxDomainBytes {
			return nil, fmt.Errorf("exitroute: domain length %d exceeds limit %d", domLenU32, maxDomainBytes)
		}
		domLen := int(domLenU32)
		var domainBlob string
		var domainOffsets []uint32
		if domLen > 0 {
			domBuf := make([]byte, domLen)
			if _, err := io.ReadFull(gz, domBuf); err != nil {
				return nil, fmt.Errorf("exitroute: read domains: %w", err)
			}
			domainBlob, domainOffsets = buildDomainIndex(string(domBuf))
		}

		buckets[code] = &regionBucket{
			v4:            v4,
			v6:            v6,
			domainBlob:    domainBlob,
			domainOffsets: domainOffsets,
		}
	}

	return &RegionData{buckets: buckets}, nil
}

// buildDomainIndex builds a compact (blob, offsets) index for binary-search
// domain lookup. When raw is already strictly sorted with no empty lines (the
// canonical EncodeRegionData output), it reuses raw in-place with zero extra
// string allocations.
func buildDomainIndex(raw string) (string, []uint32) {
	nLines := strings.Count(raw, "\n") + 1
	offsets := make([]uint32, 0, nLines)

	strictSorted := true
	prev := ""
	pos := uint32(0)
	rest := raw
	for {
		line, after, found := strings.Cut(rest, "\n")
		if line == "" || (len(offsets) > 0 && line <= prev) {
			strictSorted = false
			break
		}
		offsets = append(offsets, pos)
		prev = line
		if !found {
			break
		}
		pos += uint32(len(line) + 1)
		rest = after
	}
	if strictSorted {
		return raw, offsets
	}

	// Fallback for unsorted or non-canonical domain streams: deduplicate and sort.
	domSet := make(map[string]struct{}, nLines)
	rest = raw
	for {
		line, after, found := strings.Cut(rest, "\n")
		if line != "" {
			domSet[line] = struct{}{}
		}
		if !found {
			break
		}
		rest = after
	}
	if len(domSet) == 0 {
		return "", nil
	}
	list := make([]string, 0, len(domSet))
	for d := range domSet {
		list = append(list, d)
	}
	sort.Strings(list)

	blob := strings.Join(list, "\n")
	offsets = make([]uint32, len(list))
	pos = 0
	for i, d := range list {
		offsets[i] = pos
		pos += uint32(len(d) + 1)
	}
	return blob, offsets
}

// MatchIP reports whether ip falls within any range in the bucket for code.
// It uses O(log N) binary search with zero heap allocations.
func (d *RegionData) MatchIP(code uint16, ip netip.Addr) bool {
	if d == nil || !ip.IsValid() {
		return false
	}
	b := d.buckets[code]
	if b == nil {
		return false
	}
	ip = ip.Unmap()
	if ip.Is4() {
		a4 := ip.As4()
		v := binary.BigEndian.Uint32(a4[:])
		lo, hi := 0, len(b.v4)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if b.v4[mid].End < v {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		return lo < len(b.v4) && b.v4[lo].Start <= v
	}
	if ip.Is6() {
		a6 := ip.As16()
		lo, hi := 0, len(b.v6)
		for lo < hi {
			mid := int(uint(lo+hi) >> 1)
			if cmpIPv6(b.v6[mid].End, a6) < 0 {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		return lo < len(b.v6) && cmpIPv6(b.v6[lo].Start, a6) <= 0
	}
	return false
}

// MatchDomain reports whether host matches any domain suffix in the bucket for code.
// It walks host from most-specific to least-specific label (e.g. a.b.c -> b.c -> c).
// Empty or malformed hostnames (such as "", "...", or ".example.com") return false.
func (d *RegionData) MatchDomain(code uint16, host string) bool {
	if d == nil || host == "" {
		return false
	}
	b := d.buckets[code]
	if b == nil || len(b.domainOffsets) == 0 {
		return false
	}
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "" || h[0] == '.' || h[len(h)-1] == '.' || strings.Contains(h, "..") {
		return false
	}
	for {
		if b.hasDomain(h) {
			return true
		}
		dot := strings.IndexByte(h, '.')
		if dot < 0 || dot+1 >= len(h) {
			return false
		}
		h = h[dot+1:]
	}
}
