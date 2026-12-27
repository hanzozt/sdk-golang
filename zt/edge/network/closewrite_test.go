package network

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hanzozt/channel/v4"
	"github.com/hanzozt/channel/v4/metrics"
	"github.com/hanzozt/sdk-golang/edgexg"
	"github.com/hanzozt/sdk-golang/xgress"
	"github.com/hanzozt/sdk-golang/zt/edge"
	"github.com/stretchr/testify/require"
)

type sentChannel struct {
	NoopTestChannel
	mu   sync.Mutex
	sent []*channel.Message
}

func (self *sentChannel) Send(s channel.Sendable) error {
	self.mu.Lock()
	defer self.mu.Unlock()
	self.sent = append(self.sent, s.Msg())
	s.SendListener().NotifyBeforeWrite()
	s.SendListener().NotifyAfterWrite()
	return nil
}

func (self *sentChannel) CloseNotify() <-chan struct{} { return nil }
func (self *sentChannel) IsClosed() bool               { return false }

func (self *sentChannel) TrySend(s channel.Sendable) (bool, error) { return true, self.Send(s) }

func (self *sentChannel) messages() []*channel.Message {
	self.mu.Lock()
	defer self.mu.Unlock()
	return append([]*channel.Message(nil), self.sent...)
}

type testEnv struct {
	retransmitter *xgress.Retransmitter
	ingester      *xgress.PayloadIngester
	metrics       xgress.Metrics
}

func (self testEnv) GetRetransmitter() *xgress.Retransmitter     { return self.retransmitter }
func (self testEnv) GetPayloadIngester() *xgress.PayloadIngester { return self.ingester }
func (self testEnv) GetMetrics() xgress.Metrics                  { return self.metrics }
func (self testEnv) ReportForwardingFault(string, string)        {}

// Closing the sending side of a circuit with flow control in the SDK must end
// that side only: the end goes in the stream, behind the data, and the circuit
// itself is not ended.
func TestCloseWriteOnOwnFlowControl(t *testing.T) {
	req := require.New(t)
	done := make(chan struct{})
	defer close(done)

	registry := metrics.NewRegistry("test", nil)
	env := testEnv{metrics: xgress.NewMetrics(registry), ingester: xgress.NewPayloadIngester(done)}
	env.retransmitter = xgress.NewRetransmitter(env, registry, done)

	ch := &sentChannel{}
	mux := edge.NewChannelConnMapMux[any]()
	conn := &edgeConn{
		MsgChannel: *edge.NewEdgeMsgChannel(edge.NewSingleSdkChannel(ch), 1),
		readQ:      NewNoopSequencer[*channel.Message](done, 4),
		msgMux:     mux,
		circuitId:  "circuit",
	}
	req.NoError(mux.Add(conn))

	reply := channel.NewMessage(edge.ContentTypeStateConnected, nil)
	reply.PutBoolHeader(edge.UseXgressToSdkHeader, true)
	reply.PutStringHeader(edge.XgressCtrlIdHeader, "ctrl")
	reply.PutStringHeader(edge.XgressAddressHeader, "address")
	req.NoError(conn.setupFlowControl(reply, xgress.Initiator, func() xgress.Env { return env }))

	_, err := conn.Write([]byte("request"))
	req.NoError(err)
	req.NoError(conn.CloseWrite())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var fin bool
	for !fin {
		data := int32(-1)
		for _, msg := range ch.messages() {
			if msg.ContentType != int32(xgress.ContentTypePayloadType) {
				continue
			}
			payload, err := xgress.UnmarshallPayload(msg)
			req.NoError(err)
			req.False(payload.IsFlagEOFSet(), "the whole circuit was ended")
			req.False(payload.IsCircuitEndFlagSet(), "the whole circuit was ended")
			if bytes.Contains(payload.Data, []byte("request")) {
				data = payload.Sequence
			}
			if flags := payload.Headers[edgexg.PayloadFlagsHeader]; len(flags) > 0 {
				req.NotZero(flags[0] & byte(edge.FIN))
				req.Greater(payload.Sequence, data, "the end must follow the data")
				req.NotEqual(int32(-1), data, "the data was not sent")
				fin = true
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("no end of the sending side was sent")
		case <-time.After(10 * time.Millisecond):
		}
	}

	// the other direction still works
	_, err = conn.xgCircuit.WritePayload([]byte("answer"), nil)
	req.NoError(err)

	_, err = conn.Write([]byte("more"))
	req.Error(err)
}
