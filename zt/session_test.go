package zt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-openapi/runtime"
	"github.com/go-openapi/strfmt"
	"github.com/golang-jwt/jwt/v5"
	"github.com/hanzozt/edge-api/rest_client_api_client/session"
	"github.com/hanzozt/edge-api/rest_model"
	"github.com/hanzozt/edge-api/rest_util"
	edgeApis "github.com/hanzozt/sdk-golang/edge-apis"
	"github.com/hanzozt/sdk-golang/xgress"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zitadel/oidc/v3/pkg/oidc"
)

const routerAddr = "tls:192.0.2.1:3022"

type fakeConn struct{ edge.Conn }

func (fakeConn) Close() error { return nil }

// kept is a router connection that records whether it was closed.
type kept struct {
	edge.RouterConn
	closed atomic.Bool
}

func (r *kept) IsClosed() bool        { return r.closed.Load() }
func (r *kept) Close() error          { r.closed.Store(true); return nil }
func (r *kept) Key() string           { return routerAddr }
func (r *kept) GetRouterName() string { return "router" }
func (r *kept) Connect(*rest_model.ServiceDetail, *rest_model.SessionDetail, *edge.DialOptions, func() xgress.Env) (edge.Conn, error) {
	return fakeConn{}, nil
}

// forgetful is a controller that knows only the API session it signs in.
func forgetful(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	reply := func(status int, data any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "meta": map[string]any{}})
	}
	known := r.Header.Get("zt-session") == "new"
	switch path := strings.TrimPrefix(r.URL.Path, "/edge/client/v1"); {
	case path == "/version":
		reply(http.StatusOK, map[string]any{})
	case r.Method == http.MethodPost && path == "/authenticate":
		reply(http.StatusOK, map[string]any{
			"id": "api", "token": "new", "identityId": "id",
			"identity":    map[string]any{"id": "id", "name": "caller"},
			"authQueries": []any{},
			"expiresAt":   time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	case path == "/services" && known:
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []*rest_model.ServiceDetail{hosted()},
			"meta": map[string]any{"pagination": map[string]any{"limit": 500, "offset": 0, "totalCount": 1}},
		})
	case r.Method == http.MethodPost && path == "/sessions" && known:
		id, token, kind, svc, name := "session", "session-token", rest_model.DialBindDial, *hosted().ID, "router"
		reply(http.StatusCreated, &rest_model.SessionDetail{
			BaseEntity: rest_model.BaseEntity{ID: &id},
			ServiceID:  &svc,
			Token:      &token,
			Type:       &kind,
			EdgeRouters: []*rest_model.SessionEdgeRouter{{
				CommonEdgeRouterProperties: rest_model.CommonEdgeRouterProperties{
					Name:               &name,
					SupportedProtocols: map[string]string{"tls": routerAddr},
				},
			}},
		})
	case path == "/current-api-session" || path == "/sessions" || path == "/services":
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"UNAUTHORIZED","message":"unauthorized"},"meta":{}}`))
	default:
		reply(http.StatusNotFound, map[string]any{})
	}
}

// fake is a context signed in to a controller that serves with handler.
func fake(t *testing.T, handler http.HandlerFunc) (*ContextImpl, *ctrl) {
	c := newCtrl(t, routerAddr)
	c.srv.Config.Handler = handler
	return newHost(t, c, nil), c
}

// hung is a context whose controller answers nothing until the test ends.
func hung(t *testing.T) *ContextImpl {
	release := make(chan struct{})
	ctx, _ := fake(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) }) // runs before the server closes
	return ctx
}

func TestADialSignsInAgainWhenItsSessionIsUnknown(t *testing.T) {
	ctx, _ := fake(t, forgetful)
	ctx.Events().AddAuthenticationStateFullListener(func(Context, edgeApis.ApiSession) {
		ctx.routerConnections.Set(routerAddr, &kept{})
	})

	start := time.Now()
	conn, err := ctx.DialWithOptions(restartSvc, &DialOptions{ConnectTimeout: 5 * time.Second})
	require.NoError(t, err)
	require.NotNil(t, conn)
	require.Less(t, time.Since(start), 5*time.Second)
}

func TestADialReturnsWithItsContext(t *testing.T) {
	ctx := hung(t)
	ctx.CtrlClt.ApiSession.Store(nil)

	dial := func() {
		bounded, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := ctx.DialWithOptions(restartSvc, &DialOptions{Context: bounded})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, time.Since(start), 5*time.Second)
	}
	dial()
	dial() // the sign-in the first one started is still under way
}

func TestCloseEndsTheRefreshLoop(t *testing.T) {
	ctx := hung(t)
	var expired edgeApis.ApiSession = edgeApis.NewApiSessionLegacy("old")
	past := time.Now().Add(-time.Minute)
	ends := strfmt.DateTime(past)
	expired.(*edgeApis.ApiSessionLegacy).Detail.ExpiresAt = &ends
	ctx.CtrlClt.ApiSession.Store(&expired)

	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx.runRefreshes()
	}()
	time.Sleep(100 * time.Millisecond) // the loop is now waiting for the controller
	ctx.Close()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh loop outlived Close")
	}
}

func TestAnUnreachableControllerLeavesRouterConnections(t *testing.T) {
	ctx, c := fake(t, forgetful)
	router := &kept{}
	ctx.routerConnections.Set(routerAddr, router)
	c.srv.Close()

	require.Error(t, ctx.Authenticate())
	require.NotNil(t, ctx.CtrlClt.GetCurrentApiSession())
	require.False(t, router.IsClosed())

	ctx.CtrlClt.ApiSession.Store(nil)
	time.Sleep(2 * time.Second) // past the failed attempt
	require.Error(t, ctx.Authenticate())
	require.False(t, router.IsClosed())
}

func TestRefused(t *testing.T) {
	unreachable := &url.Error{Op: "Get", URL: "https://ctrl.example.com", Err: errors.New("connection refused")}
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"operation":      {rest_util.WrapErr(session.NewCreateSessionUnauthorized()), true},
		"undeclared 401": {fmt.Errorf("x: %w", runtime.NewAPIError("x", nil, http.StatusUnauthorized)), true},
		"oidc":           {&oidc.Error{ErrorType: oidc.InvalidGrant}, true},
		"oidc server":    {&oidc.Error{ErrorType: oidc.ServerError}, true},
		"server":         {runtime.NewAPIError("x", nil, http.StatusServiceUnavailable), false},
		"no response":    {unreachable, false},
		"nil":            {nil, false},
	} {
		require.Equal(t, tc.want, refused(tc.err), name)
	}
}

// A controller that is down from the start fails the sign-in; it does not hold it.
func TestAuthenticateReturnsWhenTheControllerIsDown(t *testing.T) {
	c := newCtrl(t, routerAddr)
	c.down.Store(true)
	ctx := newHost(t, c, nil)
	ctx.CtrlClt.ApiSession.Store(nil)

	start := time.Now()
	require.Error(t, ctx.Authenticate())
	require.Less(t, time.Since(start), 5*time.Second)
}

func TestSignIn(t *testing.T) {
	for name, tc := range map[string]struct {
		// answer handles a request in the controller's place, or reports false
		answer func(w http.ResponseWriter, r *http.Request, n int32) bool
		path   string
		check  func(t *testing.T, ctx *ContextImpl, requests, deleted *atomic.Int32)
	}{
		"callers share one attempt": {
			path: "/authenticate",
			answer: func(http.ResponseWriter, *http.Request, int32) bool {
				time.Sleep(200 * time.Millisecond)
				return false
			},
			check: func(t *testing.T, ctx *ContextImpl, requests, _ *atomic.Int32) {
				var wg sync.WaitGroup
				for range 50 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						assert.NoError(t, ctx.Authenticate())
					}()
				}
				wg.Wait()
				require.EqualValues(t, 1, requests.Load())
			},
		},
		"a refused identity is asked about less and less often": {
			path: "/authenticate",
			answer: func(w http.ResponseWriter, _ *http.Request, _ int32) bool {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"UNAUTHORIZED","message":"unauthorized"},"meta":{}}`))
				return true
			},
			check: func(t *testing.T, ctx *ContextImpl, requests, _ *atomic.Int32) {
				end := time.Now().Add(3 * time.Second)
				var wg sync.WaitGroup
				for range 50 {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for time.Now().Before(end) {
							_, err := ctx.Dial(restartSvc)
							assert.Error(t, err)
							time.Sleep(10 * time.Millisecond)
						}
					}()
				}
				wg.Wait()
				require.Positive(t, requests.Load())
				require.LessOrEqual(t, requests.Load(), int32(4))
			},
		},
		"a failed session certificate keeps nothing of the sign-in": {
			path: "/current-api-session/certificates",
			answer: func(w http.ResponseWriter, _ *http.Request, n int32) bool {
				w.Header().Set("Content-Type", "application/json")
				if n == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte("{}"))
					return true
				}
				cert, err := newTestSelfSignedCert("session", nil, time.Hour)
				assert.NoError(t, err)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{"certificate": string(cert.CertPEM)},
					"meta": map[string]any{},
				})
				return true
			},
			check: func(t *testing.T, ctx *ContextImpl, _, deleted *atomic.Int32) {
				ctx.CtrlClt.Credentials = edgeApis.NewJwtCredentials("jwt")
				old := &kept{}
				ctx.routerConnections.Set(routerAddr, old)
				ctx.Events().AddAuthenticationStateFullListener(func(Context, edgeApis.ApiSession) {
					ctx.routerConnections.Set(routerAddr, &kept{})
				})

				require.Error(t, ctx.Authenticate())
				require.Nil(t, ctx.CtrlClt.GetCurrentApiSession())
				require.False(t, old.IsClosed())
				require.EqualValues(t, 1, deleted.Load())

				time.Sleep(2 * time.Second) // past the failed attempt
				_, err := ctx.Dial(restartSvc)
				require.NoError(t, err)
				require.True(t, old.IsClosed())
			},
		},
		"a sign-in answered without a session fails": {
			path: "/authenticate",
			answer: func(w http.ResponseWriter, _ *http.Request, _ int32) bool {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{}"))
				return true
			},
			check: func(t *testing.T, ctx *ContextImpl, _, _ *atomic.Int32) {
				require.Error(t, ctx.Authenticate())
				require.Nil(t, ctx.CtrlClt.GetCurrentApiSession())
			},
		},
		"a refresh answered without a session keeps the one in hand": {
			path: "/current-api-session",
			answer: func(w http.ResponseWriter, _ *http.Request, _ int32) bool {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte("{}"))
				return true
			},
			check: func(t *testing.T, ctx *ContextImpl, _, _ *atomic.Int32) {
				var known edgeApis.ApiSession = edgeApis.NewApiSessionLegacy("new")
				ctx.CtrlClt.ApiSession.Store(&known)
				require.Error(t, ctx.Authenticate())
				require.Equal(t, known, ctx.CtrlClt.GetCurrentApiSession())
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var requests, deleted atomic.Int32
			c := newCtrl(t, routerAddr)
			c.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deleted.Add(1)
				}
				if strings.TrimPrefix(r.URL.Path, "/edge/client/v1") == tc.path && tc.answer(w, r, requests.Add(1)) {
					return
				}
				forgetful(w, r)
			})
			ctx := newHost(t, c, nil)
			ctx.CtrlClt.ApiSession.Store(nil)
			tc.check(t, ctx, &requests, &deleted)
		})
	}
}

// A router may tell a host to start over while the controller is away: the host
// binds again once the controller answers.
func TestListenerStartsOverAfterTheControllerReturns(t *testing.T) {
	r := newRouter(t)
	c := newCtrl(t, r.url)
	ctx := newHost(t, c, nil)

	listener, err := ctx.ListenWithOptions(restartSvc, &ListenOptions{ConnectTimeout: time.Second})
	require.NoError(t, err)
	r.awaitBind(t, 5*time.Second, "first bind")

	c.down.Store(true)
	r.startOver.Load().(func())()
	time.Sleep(9 * time.Second) // the 5s pause, then longer than ConnectTimeout
	c.down.Store(false)

	r.awaitBind(t, 10*time.Second, "controller answered, listener did not bind again")
	require.False(t, listener.(interface{ IsClosed() bool }).IsClosed())
}

func TestSignInKeepsConnectionsMadeSinceItBegan(t *testing.T) {
	old, young := &kept{}, &kept{}
	var ctx *ContextImpl
	ctx, _ = fake(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/authenticate") {
			ctx.routerConnections.Set("tls:192.0.2.2:3022", young)
		}
		forgetful(w, r)
	})
	ctx.CtrlClt.ApiSession.Store(nil)
	ctx.routerConnections.Set(routerAddr, old)

	require.NoError(t, ctx.Authenticate())
	require.True(t, old.IsClosed())
	require.False(t, young.IsClosed())
}

// A cancelled dial leaves both of its retry loops: the one asking for a session
// and the one waiting for a router. Its ConnectTimeout is far beyond the test.
func TestACancelledDialStopsAsking(t *testing.T) {
	// each answers a request about a session
	for name, answer := range map[string]func(c *ctrl, w http.ResponseWriter, r *http.Request){
		"no session": func(_ *ctrl, w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"INVALID","message":"invalid"},"meta":{}}`))
		},
		"no router": func(c *ctrl, w http.ResponseWriter, r *http.Request) {
			session := c.session()
			kind := rest_model.DialBindDial
			session.Type, session.EdgeRouters = &kind, nil
			status := http.StatusOK
			if r.Method == http.MethodPost {
				status = http.StatusCreated
			}
			c.reply(w, status, session)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			c := newCtrl(t, routerAddr)
			c.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if !strings.HasPrefix(strings.TrimPrefix(r.URL.Path, "/edge/client/v1"), "/sessions") {
					c.reply(w, http.StatusNotFound, map[string]any{})
					return
				}
				requests.Add(1)
				answer(c, w, r)
			})
			ctx := newHost(t, c, nil)

			cancelled, cancel := context.WithCancel(context.Background())
			done := make(chan error)
			go func() {
				_, err := ctx.DialWithOptions(restartSvc, &DialOptions{Context: cancelled, ConnectTimeout: time.Minute})
				done <- err
			}()
			require.Eventually(t, func() bool { return requests.Load() > 2 }, 5*time.Second, 10*time.Millisecond)
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)

			require.Eventually(t, func() bool {
				stacks := make([]byte, 1<<20)
				return !bytes.Contains(stacks[:goruntime.Stack(stacks, true)], []byte("(*ContextImpl).dial("))
			}, 5*time.Second, 100*time.Millisecond, "the dial went on after its context")
		})
	}
}

// slow is a router connection that answers after its caller has gone.
type slow struct {
	kept
	closed chan struct{}
}

func (r *slow) Connect(*rest_model.ServiceDetail, *rest_model.SessionDetail, *edge.DialOptions, func() xgress.Env) (edge.Conn, error) {
	time.Sleep(500 * time.Millisecond)
	return lateConn{closed: r.closed}, nil
}

type lateConn struct {
	edge.Conn
	closed chan struct{}
}

func (c lateConn) Close() error { close(c.closed); return nil }

func TestALateConnectionIsClosed(t *testing.T) {
	ctx, _ := fake(t, forgetful)
	var known edgeApis.ApiSession = edgeApis.NewApiSessionLegacy("new")
	ctx.CtrlClt.ApiSession.Store(&known)
	router := &slow{closed: make(chan struct{})}
	ctx.routerConnections.Set(routerAddr, router)

	bounded, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	conn, err := ctx.DialWithOptions(restartSvc, &DialOptions{Context: bounded})
	require.Nil(t, conn)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	select {
	case <-router.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the late connection was left open")
	}
}

// issuer is a controller whose bind tokens name the API session they were made
// under, and which knows only the latest API session.
type issuer struct {
	*ctrl
	sync.Mutex
	signIns int
	current string // the API session it knows, none after forget
}

func (c *issuer) forget() {
	c.Lock()
	defer c.Unlock()
	c.current = ""
}

func (c *issuer) serve(w http.ResponseWriter, r *http.Request) {
	c.Lock()
	defer c.Unlock()
	w.Header().Set("Content-Type", "application/json")
	refuse := func() {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"UNAUTHORIZED","message":"unauthorized"},"meta":{}}`))
	}
	known := c.current != "" && r.Header.Get("zt-session") == c.current

	switch path := strings.TrimPrefix(r.URL.Path, "/edge/client/v1"); {
	case path == "/version":
		c.reply(w, http.StatusOK, map[string]any{})
	case r.Method == http.MethodPost && path == "/authenticate":
		c.signIns++
		c.current = fmt.Sprintf("api-%d", c.signIns)
		c.reply(w, http.StatusOK, map[string]any{
			"id": c.current, "token": c.current, "identityId": "id",
			"identity":    map[string]any{"id": "id", "name": "host"},
			"authQueries": []any{},
			"expiresAt":   time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	case !known:
		refuse()
	case r.Method == http.MethodPost && path == "/sessions":
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &edgeApis.ServiceAccessClaims{
			RegisteredClaims: jwt.RegisteredClaims{
				ID:       "session",
				Subject:  *hosted().ID,
				IssuedAt: jwt.NewNumericDate(time.Now()),
			},
			ApiSessionId: c.current,
			Type:         string(rest_model.DialBindBind),
		}).SignedString([]byte("key"))
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		session := c.session()
		session.Token = &token
		c.reply(w, http.StatusCreated, session)
	case path == "/services/"+*hosted().ID+"/edge-routers":
		claims := &edgeApis.ServiceAccessClaims{}
		_, _, err := jwt.NewParser().ParseUnverified(r.Header.Get("session-token"), claims)
		if err != nil || claims.ApiSessionId != c.current {
			refuse()
			return
		}
		c.reply(w, http.StatusOK, map[string]any{"edgeRouters": c.session().EdgeRouters})
	case path == "/services":
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []*rest_model.ServiceDetail{hosted()},
			"meta": map[string]any{"pagination": map[string]any{"limit": 500, "offset": 0, "totalCount": 1}},
		})
	default:
		c.reply(w, http.StatusNotFound, map[string]any{})
	}
}

// A bind token dies with the API session it names, so a hosted service needs a
// new session after a new sign-in.
func TestListenerBindsAgainAfterANewSignIn(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the 30s session refresh floor")
	}
	r := newRouter(t)
	c := &issuer{ctrl: newCtrl(t, r.url), current: "api-session-token"}
	c.srv.Config.Handler = http.HandlerFunc(c.serve)
	ctx := newHost(t, c.ctrl, nil)

	listener, err := ctx.ListenWithOptions(restartSvc, &ListenOptions{ConnectTimeout: 20 * time.Second})
	require.NoError(t, err)
	first := r.awaitBind(t, 5*time.Second, "first bind")

	time.Sleep(31 * time.Second) // a refresh is skipped within 30s of the last one
	c.forget()
	r.stop()
	r.start()

	next := r.awaitBind(t, 10*time.Second, "new sign-in, listener did not bind again")
	require.NotEqual(t, first, next)
	require.False(t, listener.(interface{ IsClosed() bool }).IsClosed())
}

func TestAConnectionMadeAsTheContextClosesIsClosed(t *testing.T) {
	r := newRouter(t)
	ctx := newHost(t, newCtrl(t, r.url), nil)
	ctx.Close()

	result := ctx.connectEdgeRouter("router", r.url)
	require.ErrorIs(t, result.err, errContextClosed)

	// a closed connection takes itself out of the map
	require.Eventually(t, func() bool {
		conn, found := ctx.routerConnections.Get(r.url)
		return !found || conn.IsClosed()
	}, time.Second, 10*time.Millisecond)
}
