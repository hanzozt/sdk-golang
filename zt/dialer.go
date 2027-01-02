package zt

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/hanzozt/edge-api/rest_model"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"math"
	"net"
	"strconv"
	"time"
)

type Dialer interface {
	Dial(network, address string) (net.Conn, error)
}

type ContextDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

type dialer struct {
	fallback   Dialer
	context    context.Context
	collection *CtxCollection
}

// Deprecated: NewDialer will return a dialer from the DefaultCollection that will iterate over the Context instances
// inside the collection searching for the context that best matches the service.
//
// It is suggested that implementations construct their own CtxCollection and use the NewDialer/NewDialerWithFallback present there.
//
// If a matching service is not found, an error is returned. Matching is based on Match() logic in edge.InterceptV1Config.
func NewDialer() Dialer {
	return DefaultCollection.NewDialer()
}

// Deprecated: NewDialerWithFallback will return a dialer from the DefaultCollection that will iterate over the Context
// instances inside the collection searching for the context that best matches the service.
//
// It is suggested that implementations construct their own CtxCollection and use the NewDialer/NewDialerWithFallback present there.
//
// If a matching service is not found, a dial is attempted with the fallback dialer. Matching is based on Match() logic
// in edge.InterceptV1Config.
func NewDialerWithFallback(ctx context.Context, fallback Dialer) Dialer {
	return DefaultCollection.NewDialerWithFallback(ctx, fallback)
}

func (dialer *dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return dialer.dial(ctx, network, address)
}

func (dialer *dialer) Dial(network, address string) (net.Conn, error) {
	return dialer.dial(dialer.context, network, address)
}

// dial dials address within ctx, which may be nil.
func (dialer *dialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, portString, err := net.SplitHostPort(address)

	if err != nil {
		return nil, err
	}

	port, err := strconv.Atoi(portString)
	if err != nil {
		return nil, err
	}

	network = normalizeProtocol(network)

	var ztx Context
	var service *rest_model.ServiceDetail
	var bestFound = false
	best := math.MaxInt
	dialer.collection.ForAll(func(candidate Context) {
		if bestFound {
			return
		}

		srv, score, err := candidate.GetServiceForAddr(network, host, uint16(port))
		if err == nil {
			if score < best {
				best = score
				ztx = candidate
				service = srv
			}

			if score == 0 { // best possible score
				bestFound = true
			}
		}
	})

	if ztx != nil && service != nil {
		return ztx.(*ContextImpl).dialServiceFromAddr(ctx, *service.Name, network, host, uint16(port))
	}

	if dialer.fallback != nil {
		ctxDialer, ok := dialer.fallback.(ContextDialer)
		if ok && ctx != nil {
			return ctxDialer.DialContext(ctx, network, address)
		} else {
			return dialer.fallback.Dial(network, address)
		}
	}

	return nil, fmt.Errorf("address [%s:%s:%d] is not intercepted by any zt context", network, host, port)
}

// DialWithOptions dials serviceName. With options.Context set it returns as soon
// as that context is done, whatever the dial is waiting for.
func (self *ContextImpl) DialWithOptions(serviceName string, options *DialOptions) (edge.Conn, error) {
	ctx := options.Context
	if ctx == nil {
		return self.dial(context.Background(), serviceName, options)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("unable to dial service '%s' (%w)", serviceName, err)
	}

	bounded := *options
	if deadline, ok := ctx.Deadline(); ok {
		if left := max(time.Until(deadline), time.Millisecond); bounded.ConnectTimeout == 0 || left < bounded.ConnectTimeout {
			bounded.ConnectTimeout = left
		}
	}

	type result struct {
		conn edge.Conn
		err  error
	}
	// unbuffered, so a connection has one owner: the caller, or else the dial
	done := make(chan result)
	go func() {
		conn, err := self.dial(ctx, serviceName, &bounded)
		select {
		case done <- result{conn, err}:
		case <-ctx.Done():
			if err == nil {
				_ = conn.Close()
			}
		}
	}()

	select {
	case r := <-done:
		return r.conn, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("unable to dial service '%s' (%w)", serviceName, ctx.Err())
	}
}

func (self *ContextImpl) dialServiceFromAddr(ctx context.Context, service, network, host string, port uint16) (edge.Conn, error) {
	appdata := make(map[string]any)
	appdata["dst_protocol"] = network
	appdata["dst_port"] = strconv.Itoa(int(port))
	ip := net.ParseIP(host)
	if len(ip) != 0 {
		appdata["dst_ip"] = host
	} else {
		appdata["dst_hostname"] = host
	}

	appdataJson, _ := json.Marshal(appdata)

	return self.DialWithOptions(service, &DialOptions{
		ConnectTimeout: 5 * time.Second,
		AppData:        appdataJson,
		Context:        ctx,
	})
}

func normalizeProtocol(proto string) string {
	switch proto {
	case "tcp", "tcp4", "tcp6":
		return "tcp"
	case "udp", "udp4", "udp6":
		return "udp"
	default:
		return proto
	}
}
