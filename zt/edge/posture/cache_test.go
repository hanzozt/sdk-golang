package posture

import (
	"testing"

	"github.com/hanzozt/edge-api/rest_model"
)

type services []*rest_model.ServiceDetail

func (s services) GetActiveDialServices() []*rest_model.ServiceDetail { return s }
func (s services) GetActiveBindServices() []*rest_model.ServiceDetail { return nil }

type responses struct{ sent int }

func (r *responses) SendPostureResponse(rest_model.PostureResponseCreate) error {
	r.sent++
	return nil
}

func (r *responses) SendPostureResponseBulk(all []rest_model.PostureResponseCreate) error {
	r.sent += len(all)
	return nil
}

func TestEvaluateReadsTheMachineOnlyWhenAsked(t *testing.T) {
	id, kind := "query", rest_model.PostureCheckTypeOS
	asks := &rest_model.ServiceDetail{PostureQueries: []*rest_model.PostureQueries{{
		PolicyType:     rest_model.DialBindDial,
		PostureQueries: []*rest_model.PostureQuery{{BaseEntity: rest_model.BaseEntity{ID: &id}, QueryType: &kind}},
	}}}

	for _, tc := range []struct {
		name        string
		active      services
		reads, sent int
	}{
		{"no service", nil, 0, 0},
		{"a service without checks", services{{}}, 0, 0},
		{"a service that asks for the system", services{asks}, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan struct{})
			defer close(done)
			got, reads := &responses{}, 0
			cache := NewCache(tc.active, got, nil, done)
			cache.SetOsProviderFunc(func() OsInfo { reads++; return OsInfo{Type: "linux", Version: "1.0.0"} })
			cache.Evaluate()
			cache.Evaluate()
			if reads != tc.reads || got.sent != tc.sent {
				t.Fatalf("read the system %d times and sent %d answers, want %d and %d", reads, got.sent, tc.reads, tc.sent)
			}
		})
	}
}
