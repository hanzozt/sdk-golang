package zt

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	edgeApis "github.com/hanzozt/sdk-golang/edge-apis"
	"github.com/hanzozt/sdk-golang/zt/edge"
	cmap "github.com/orcaman/concurrent-map/v2"
	"github.com/stretchr/testify/require"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"golang.org/x/oauth2"
)

// behind is a router that refuses a token until it has been offered often enough.
type behind struct {
	edge.RouterConn
	refuses int64
	offered atomic.Int64
}

func (r *behind) IsClosed() bool { return false }
func (r *behind) UpdateToken([]byte, time.Duration) error {
	if r.offered.Add(1) <= r.refuses {
		return errors.New("token is not valid yet")
	}
	return nil
}

func TestARefusedTokenIsOfferedAgain(t *testing.T) {
	ctx := &ContextImpl{routerConnections: cmap.New[edge.RouterConn](), closeNotify: make(chan struct{})}
	once, never := &behind{refuses: 1}, &behind{refuses: 100}
	ctx.routerConnections.Set("once", once)
	ctx.routerConnections.Set("never", never)

	session := &edgeApis.ApiSessionOidc{OidcTokens: &oidc.Tokens[*oidc.IDTokenClaims]{Token: &oauth2.Token{AccessToken: "t"}}}
	start := time.Now()
	err := ctx.updateTokenOnAllErs(session)
	require.ErrorContains(t, err, "never")
	require.NotContains(t, err.Error(), "ER once")
	require.EqualValues(t, 2, once.offered.Load())
	require.EqualValues(t, 4, never.offered.Load())
	require.Less(t, time.Since(start), 9*time.Second)
}

func TestASessionIsRenewedAMinuteBeforeItEnds(t *testing.T) {
	end := time.Now().Add(30 * time.Minute)
	require.Equal(t, end.Add(-time.Minute), renewAt(end))
	soon := time.Now().Add(time.Minute)
	require.InDelta(t, 30, time.Until(renewAt(soon)).Seconds(), 1)
}
