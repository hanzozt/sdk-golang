package edge

import "time"

// Hanzo SDK extension HZD v1. Reserve this tag in the channel hello header
// and message namespaces. No protobuf fields or circuit IDs. A router may
// only suggest avoiding its own channel. A hint never authorizes a dial.
const (
	SupportsAdmissionDrainHeader int32 = 0x485a4401
	ContentTypeAdmissionDrain    int32 = 0x485a4401
	AdmissionDrainWindow               = 45 * time.Second
)
