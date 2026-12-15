//go:build !linux && !darwin && !windows

package netiface

func osDefaultRoute() DefaultRoute {
	return DefaultRoute{}
}
