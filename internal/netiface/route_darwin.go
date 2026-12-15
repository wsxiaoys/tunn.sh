//go:build darwin

package netiface

import (
	"errors"
	"net"
	"syscall"
)

func osDefaultRoute() DefaultRoute {
	buf, err := fetchDarwinRIB()
	if err != nil || len(buf) == 0 {
		return DefaultRoute{}
	}
	cache := make(map[int]string)
	ifaceName := func(idx int) string {
		if idx <= 0 {
			return ""
		}
		if name, ok := cache[idx]; ok {
			return name
		}
		var name string
		if ifc, err := net.InterfaceByIndex(idx); err == nil && ifc != nil {
			name = ifc.Name
		}
		cache[idx] = name
		return name
	}
	return parseDarwinRIB(buf, ifaceName)
}

func fetchDarwinRIB() ([]byte, error) {
	const maxTries = 3
	for try := 0; try < maxTries; try++ {
		buf, err := syscall.RouteRIB(syscall.NET_RT_DUMP, 0)
		if err != nil {
			if errors.Is(err, syscall.ENOMEM) && try+1 < maxTries {
				continue
			}
			return nil, err
		}
		return buf, nil
	}
	return nil, nil
}
