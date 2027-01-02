package zt

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzozt/edge-api/rest_model"
	"github.com/hanzozt/channel/v4/metrics"
	edgeApis "github.com/hanzozt/sdk-golang/edge-apis"
	"github.com/hanzozt/sdk-golang/zt/edge"
	cmap "github.com/orcaman/concurrent-map/v2"
	"github.com/stretchr/testify/require"
)

// heldConn is a connection to a router that the context already holds.
type heldConn struct {
	edge.RouterConn
	name string
}

func (c heldConn) IsClosed() bool        { return false }
func (c heldConn) GetRouterName() string { return c.name }
func (c heldConn) Key() string           { return "held" }

// waiting is a context whose controller answers a session refresh with a
// router that has the given addresses, and counts how often it was asked.
func waiting(t *testing.T, addresses string) (*ContextImpl, *atomic.Int64) {
	asked := &atomic.Int64{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		if r.URL.Path != "/edge/client/v1/sessions/s1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		asked.Add(1)
		_, _ = w.Write([]byte(`{"meta":{},"data":{"id":"s1","serviceId":"svc","type":"Dial","token":"t","edgeRouters":[{"name":"r1","supportedProtocols":{` + addresses + `}}]}}`))
	}))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	u, err := url.Parse(srv.URL + "/edge/client/v1")
	require.NoError(t, err)
	return &ContextImpl{
		options:           &Options{},
		metrics:           metrics.NewRegistry("test", nil),
		routerConnections: cmap.New[edge.RouterConn](),
		sessions:          cmap.New[*rest_model.SessionDetail](),
		CtrlClt:           &CtrlClient{ClientApiClient: edgeApis.NewClientApiClient([]*url.URL{u}, roots, nil)},
	}, asked
}

func listing(protocols map[string]string) *rest_model.SessionDetail {
	id, service, name, token, kind := "s1", "svc", "r1", "t", rest_model.DialBindDial
	return &rest_model.SessionDetail{
		BaseEntity: rest_model.BaseEntity{ID: &id},
		ServiceID:  &service,
		Token:      &token,
		Type:       &kind,
		EdgeRouters: []*rest_model.SessionEdgeRouter{{
			CommonEdgeRouterProperties: rest_model.CommonEdgeRouterProperties{Name: &name, SupportedProtocols: protocols},
		}},
	}
}

func choose(t *testing.T, ctx *ContextImpl, session *rest_model.SessionDetail) (edge.RouterConn, error, time.Duration) {
	start := time.Now()
	conn, err := ctx.getEdgeRouterConn(session, &edge.DialOptions{ConnectTimeout: 3 * time.Second})
	t.Logf("%v after %s", err, time.Since(start))
	return conn, err, time.Since(start)
}

func TestARefusingRouterIsNotWaitedFor(t *testing.T) {
	ctx, _ := waiting(t, ``)
	_, err, took := choose(t, ctx, listing(map[string]string{"tls": "tls:127.0.0.1:1"}))
	require.Error(t, err)
	require.Less(t, took, time.Second)
}

func TestARouterWithoutAnAddressIsAskedForOnceMore(t *testing.T) {
	ctx, asked := waiting(t, ``)
	ctx.sessions.Set("svc:Dial", listing(nil))
	_, err, took := choose(t, ctx, listing(nil))
	require.Error(t, err)
	require.Less(t, took, time.Second)
	require.EqualValues(t, 1, asked.Load())
	require.Zero(t, ctx.sessions.Count(), "a session that lists nothing to dial was kept")
}

func TestAHeldConnectionServesARouterWithoutAnAddress(t *testing.T) {
	ctx, _ := waiting(t, ``)
	ctx.routerConnections.Set("tls:r1:3022", heldConn{name: "r1"})
	conn, err, took := choose(t, ctx, listing(nil))
	require.NoError(t, err)
	require.Equal(t, "r1", conn.GetRouterName())
	require.Less(t, took, time.Second)
}

// A dial gives up no sooner than its connect timeout says, and asks the
// controller further apart each time until then.
func TestADialWaitsForARouterWithoutSpinning(t *testing.T) {
	ctx, asked := waiting(t, ``)
	start := time.Now()
	id, name := "svc", "ingress"
	_, err := ctx.dialWhenRouted(context.Background(), &rest_model.ServiceDetail{BaseEntity: rest_model.BaseEntity{ID: &id}, Name: &name},
		listing(nil), &edge.DialOptions{ConnectTimeout: 3 * time.Second})
	require.ErrorIs(t, err, errNoRouter)
	require.Greater(t, time.Since(start), 2*time.Second)
	require.Less(t, asked.Load(), int64(10))
}
