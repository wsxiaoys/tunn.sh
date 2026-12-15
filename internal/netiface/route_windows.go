//go:build windows

package netiface

import (
	"net"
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

	ifaceInfos := make(map[uint32]ifaceInfo)
	ifaceEntries := make(map[ifaceEntryKey]ifaceEntry)

	lookupIface := func(idx uint32) (string, bool) {
		if info, ok := ifaceInfos[idx]; ok {
			return info.name, info.up
		}
		var info ifaceInfo
		if ifc, err := net.InterfaceByIndex(int(idx)); err == nil && ifc != nil {
			info.name = ifc.Name
			info.up = ifc.Flags&net.FlagUp != 0 && ifc.Flags&net.FlagLoopback == 0
		}
		ifaceInfos[idx] = info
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
		name, up := lookupIface(row.InterfaceIndex)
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
