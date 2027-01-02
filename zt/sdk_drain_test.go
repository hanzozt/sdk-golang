package zt

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzozt/channel/v4"
	"github.com/hanzozt/channel/v4/metrics"
	"github.com/hanzozt/edge-api/rest_model"
	"github.com/hanzozt/sdk-golang/xgress"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"github.com/hanzozt/sdk-golang/zt/edge/network"
	cmap "github.com/orcaman/concurrent-map/v2"
)

// Exercise the SDK's real cached-session router selection, replacing only
// RouterConn.Connect with synthetic service traffic on an in-memory pipe.
type drainRouter struct {
	edge.RouterConn
	name   string
	dials  atomic.Int64
	reject atomic.Bool
	wg     sync.WaitGroup
}

func (r *drainRouter) GetRouterName() string { return r.name }
func (r *drainRouter) Key() string           { return "tls:" + r.name + ":3022" }
func (r *drainRouter) IsClosed() bool        { return false }

type drainStream struct {
	edge.Conn
	p net.Conn
}

func (s *drainStream) Read(b []byte) (int, error)  { return s.p.Read(b) }
func (s *drainStream) Write(b []byte) (int, error) { return s.p.Write(b) }
func (s *drainStream) Close() error                { return s.p.Close() }

var errDraining = errors.New("synthetic router withdrawing")

func (r *drainRouter) Connect(*rest_model.ServiceDetail, *rest_model.SessionDetail, *edge.DialOptions, func() xgress.Env) (edge.Conn, error) {
	r.dials.Add(1)
	if r.reject.Load() {
		return nil, errDraining
	}
	a, b := net.Pipe()
	deadline := time.Now().Add(5 * time.Second)
	a.SetDeadline(deadline)
	b.SetDeadline(deadline)
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer b.Close()
		var data [1]byte
		for {
			if _, e := io.ReadFull(b, data[:]); e != nil {
				return
			}
			if _, e := b.Write([]byte{r.name[1]}); e != nil {
				return
			}
		}
	}()
	return &drainStream{p: a}, nil
}

type drainBinding struct {
	channel.Binding
	handler channel.ReceiveHandlerF
}

func (b *drainBinding) AddReceiveHandlerF(typ int32, h channel.ReceiveHandlerF) {
	if typ == edge.ContentTypeAdmissionDrain {
		b.handler = h
	}
}
func (*drainBinding) GetChannel() channel.Channel                        { return nil }
func (*drainBinding) AddCloseHandler(channel.CloseHandler)               {}
func (*drainBinding) AddTypedReceiveHandler(channel.TypedReceiveHandler) {}

type capableRouter struct{ *drainRouter }

func (c capableRouter) AdmissionDraining() bool {
	return c.RouterConn.(interface{ AdmissionDraining() bool }).AdmissionDraining()
}

func TestSyntheticRouterWithdrawal(t *testing.T) {
	a, b := &drainRouter{name: "r1"}, &drainRouter{name: "r2"}
	defer a.wg.Wait()
	defer b.wg.Wait()
	ctx := &ContextImpl{sessions: cmap.New[*rest_model.SessionDetail](), options: &Options{}, metrics: metrics.NewRegistry("test", nil), routerConnections: cmap.New[edge.RouterConn](), closeNotify: make(chan struct{})}
	for i, r := range []*drainRouter{a, b} {
		ctx.routerConnections.Set(r.Key(), r)
		ctx.metrics.Histogram("latency." + r.Key()).Update(int64(i + 1))
	}
	session := func(routers ...*drainRouter) *rest_model.SessionDetail {
		s := listing(nil)
		s.EdgeRouters = nil
		for _, r := range routers {
			s.EdgeRouters = append(s.EdgeRouters, &rest_model.SessionEdgeRouter{CommonEdgeRouterProperties: rest_model.CommonEdgeRouterProperties{Name: &r.name, SupportedProtocols: map[string]string{"tls": r.Key()}}})
		}
		return s
	}
	dial := func() (edge.Conn, error) {
		s, err := ctx.GetSession("svc")
		if err != nil {
			return nil, err
		}
		return ctx.dialWhenRouted(context.Background(), &rest_model.ServiceDetail{}, s, &edge.DialOptions{ConnectTimeout: time.Second})
	}
	check := func(c edge.Conn, want byte) {
		var data [1]byte
		if _, e := c.Write([]byte{1}); e != nil {
			t.Error(e)
			return
		}
		if _, e := io.ReadFull(c, data[:]); e != nil || data[0] != want {
			t.Errorf("got %q err=%v want %q", data[0], e, want)
		}
	}
	ctx.cacheSession("create", session(a, b))
	active, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	check(active, '1')
	batch := func(want byte) {
		var wg sync.WaitGroup
		for range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, e := dial()
				if e != nil {
					t.Error(e)
					return
				}
				defer c.Close()
				check(c, want)
			}()
		}
		for range 8 {
			check(active, '1')
		}
		wg.Wait()
	}
	batch('1')
	a.reject.Store(true)
	if _, err = dial(); !errors.Is(err, errDraining) {
		t.Fatalf("unexpected fallback: %v", err)
	}
	if b.dials.Load() != 0 {
		t.Fatal("unexpected second router dial")
	}
	// Upgrade one channel only. Until it receives a hint the fastest
	// router wins. After the hint even a stale session uses its held peer.
	a.RouterConn = network.NewEdgeConnFactory(a.name, a.Key(), nil)
	binding := new(drainBinding)
	if e := a.RouterConn.BindChannel(binding); e != nil || binding.handler == nil {
		t.Fatal("missing drain handler", e)
	}
	ctx.routerConnections.Set(a.Key(), capableRouter{a})
	binding.handler(channel.NewMessage(edge.ContentTypeAdmissionDrain, nil), nil)
	batch('2')
	// A new session naming only the draining channel may still use it.
	a.reject.Store(false)
	ctx.cacheSession("refresh", session(a))
	batch('1')
	ctx.cacheSession("refresh", session(b))
	batch('2')
	if a.dials.Load() != 66 || b.dials.Load() != 64 {
		t.Fatalf("dials r1=%d r2=%d", a.dials.Load(), b.dials.Load())
	}
	// When both held peers are draining, retain normal latency order.
	b.RouterConn = network.NewEdgeConnFactory(b.name, b.Key(), nil)
	second := new(drainBinding)
	if e := b.RouterConn.BindChannel(second); e != nil || second.handler == nil {
		t.Fatal("missing peer handler", e)
	}
	ctx.routerConnections.Set(b.Key(), capableRouter{b})
	second.handler(channel.NewMessage(edge.ContentTypeAdmissionDrain, nil), nil)
	ctx.cacheSession("refresh", session(b, a))
	batch('1')
	check(active, '1')
}
