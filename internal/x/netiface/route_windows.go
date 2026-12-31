//go:build windows

package netiface

import (
	"net/netip"
	"unsafe"

	"golang.org/x/sys/windows"
)

func osDefaultRoute() DefaultRoute {
	var table *windows.MibIpForwardTable2
	if err := windows.GetIpForwardTable2(windows.AF_UNSPEC, &table); err != nil || table == nil {
		return DefaultRoute{}
	}
	defer windows.FreeMibTable(unsafe.Pointer(table))

	type ifaceInfo struct {
		name string
		up   bool
	}
	type ifaceEntryKey struct {
		family uint16
		luid   uint64
	}
	type ifaceEntry struct {
		metric       uint32
		disconnected bool
	}

	ifaceInfos := make(map[uint64]ifaceInfo)
	ifaceEntries := make(map[ifaceEntryKey]ifaceEntry)

	lookupIface := func(luid uint64) (string, bool) {
		if luid == 0 {
			return "", false
		}
		if info, ok := ifaceInfos[luid]; ok {
			return info.name, info.up
		}
		var info ifaceInfo
		var ifRow windows.MibIfRow2
		ifRow.InterfaceLuid = luid
		if err := windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &ifRow); err == nil {
			info.name = windows.UTF16ToString(ifRow.Alias[:])
			info.up = ifRow.OperStatus == windows.IfOperStatusUp && ifRow.Type != windows.IF_TYPE_SOFTWARE_LOOPBACK
		}
		ifaceInfos[luid] = info
		return info.name, info.up
	}

	lookupIfaceEntry := func(family uint16, luid uint64) ifaceEntry {
		k := ifaceEntryKey{family: family, luid: luid}
		if e, ok := ifaceEntries[k]; ok {
			return e
		}
		var row windows.MibIpInterfaceRow
		row.Family = family
		row.InterfaceLuid = luid
		var e ifaceEntry
		if err := windows.GetIpInterfaceEntry(&row); err == nil {
			e.metric = row.Metric
			e.disconnected = row.Connected == 0
		}
		ifaceEntries[k] = e
		return e
	}

	rows := table.Rows()
	candidates := make([]winRouteCandidate, 0, 8)
	for i := range rows {
		row := &rows[i]
		if row.DestinationPrefix.PrefixLength != 0 || row.InterfaceIndex == 0 || row.Loopback != 0 {
			continue
		}
		family := row.DestinationPrefix.Prefix.Family
		var isV6 bool
		switch family {
		case windows.AF_INET:
			isV6 = false
		case windows.AF_INET6:
			isV6 = true
		default:
			continue
		}
		name, up := lookupIface(row.InterfaceLuid)
		if !up || name == "" {
			continue
		}
		entry := lookupIfaceEntry(family, row.InterfaceLuid)
		if entry.disconnected {
			continue
		}
		effMetric := uint64(row.Metric) + uint64(entry.metric)
		candidates = append(candidates, winRouteCandidate{
			IsV6:            isV6,
			Iface:           name,
			NextHop:         winRawSockaddrAddr(&row.NextHop),
			EffectiveMetric: effMetric,
		})
	}
	return selectWinDefaultRoute(candidates)
}

func winRawSockaddrAddr(sa *windows.RawSockaddrInet) netip.Addr {
	switch sa.Family {
	case windows.AF_INET:
		v4 := (*windows.RawSockaddrInet4)(unsafe.Pointer(sa))
		ip := netip.AddrFrom4(v4.Addr)
		if ip.IsUnspecified() {
			return netip.Addr{}
		}
		return ip
	case windows.AF_INET6:
		v6 := (*windows.RawSockaddrInet6)(unsafe.Pointer(sa))
		ip := netip.AddrFrom16(v6.Addr)
		if ip.IsUnspecified() {
			return netip.Addr{}
		}
		return ip
	default:
		return netip.Addr{}
	}
}
