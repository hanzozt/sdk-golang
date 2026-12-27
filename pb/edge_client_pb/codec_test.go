package edge_client_pb

import (
	"reflect"
	"testing"
	"time"

	"github.com/hanzozt/channel/v4/codec"
)

func TestPostureResponsesBinaryRoundTrip(t *testing.T) {
	ts := codec.NewTimestamp(time.Unix(1700000000, 500).UTC())
	orig := &PostureResponses{
		Responses: []*PostureResponse{
			{Type: &PostureResponse_Domain_{Domain: &PostureResponse_Domain{Name: "corp.hanzo.ai"}}},
			{Type: &PostureResponse_Macs_{Macs: &PostureResponse_Macs{Addresses: []string{"aa:bb:cc:dd:ee:ff"}}}},
			{Type: &PostureResponse_Os{Os: &PostureResponse_OperatingSystem{Type: "Linux", Version: "6.8", Build: "1"}}},
			{Type: &PostureResponse_ProcessList_{ProcessList: &PostureResponse_ProcessList{
				Processes: []*PostureResponse_Process{{Path: "/usr/bin/zt", IsRunning: true, Hash: "abc", SignerFingerprints: []string{"fp1"}}},
			}}},
			{Type: &PostureResponse_Woken_{Woken: &PostureResponse_Woken{Time: ts}}},
			{Type: &PostureResponse_Unlocked_{Unlocked: &PostureResponse_Unlocked{Time: ts}}},
			{Type: &PostureResponse_TotpToken_{TotpToken: &PostureResponse_TotpToken{Token: "jwt-tok", Code: "123456"}}},
		},
	}

	raw, err := codec.Marshal(orig)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded PostureResponses
	if err := codec.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !reflect.DeepEqual(orig, &decoded) {
		t.Fatalf("round-trip mismatch:\ngot:  %+v\nwant: %+v", &decoded, orig)
	}
}
