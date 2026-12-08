package serviceclient

import (
	"context"
	"net"
)

type netDialerWithTimeout struct {
	timeout interface{ Nanoseconds() int64 }
}

func (d *netDialerWithTimeout) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	var dialer net.Dialer
	dialer.Timeout = connectTimeout
	return dialer.DialContext(ctx, network, address)
}
