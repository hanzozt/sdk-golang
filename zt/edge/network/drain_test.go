package network

import (
	"testing"
	"time"

	"github.com/hanzozt/channel/v4"
	"github.com/hanzozt/sdk-golang/zt/edge"
)

func TestAdmissionDrainScopedAndTransient(t *testing.T) {
	var a, b routerConn
	m := channel.NewMessage(edge.ContentTypeAdmissionDrain, nil)
	bad := channel.NewMessage(edge.ContentTypeAdmissionDrain, nil)
	bad.PutUint32Header(edge.ConnIdHeader, 1)
	for _, invalid := range []*channel.Message{bad, channel.NewMessage(edge.ContentTypeAdmissionDrain, []byte{1}), channel.NewMessage(edge.ContentTypeDial, nil)} {
		a.handleAdmissionDrain(invalid, nil)
		if a.AdmissionDraining() {
			t.Fatal("accepted invalid drain signal")
		}
	}
	a.handleAdmissionDrain(m, nil)
	if !a.AdmissionDraining() || b.AdmissionDraining() {
		t.Fatal("drain not scoped to receiving channel")
	}
	past := time.Now().Add(-time.Second)
	a.admissionUntil.Store(&past)
	a.handleAdmissionDrain(m, nil)
	if a.AdmissionDraining() {
		t.Fatal("a duplicate hint extended the window")
	}
}
