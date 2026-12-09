package sdp

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// FuzzRecord: the SDP record comes from the mouse through Windows' cache. Whatever it
// holds, reading and patching it must not panic, and a patch that succeeds must read
// back and restore exactly.
func FuzzRecord(f *testing.F) {
	record, _ := hex.DecodeString(recordHex)
	f.Add(record)
	f.Add(record[:40])
	f.Add([]byte{0x35, 0x03, 0x09, 0x02, 0x06})
	f.Fuzz(func(t *testing.T, record []byte) {
		orig, err := Descriptor(record)
		if err != nil {
			return
		}
		patched, err := WithDescriptor(record, Patched)
		if err != nil {
			return
		}
		if got, err := Descriptor(patched); err != nil || !bytes.Equal(got, Patched) {
			t.Fatalf("patched record reads back %x, %v", got, err)
		}
		back, err := WithDescriptor(patched, orig)
		if err != nil {
			t.Fatalf("restoring: %v", err)
		}
		if got, _ := Descriptor(back); !bytes.Equal(got, orig) {
			t.Fatalf("restored descriptor differs")
		}
	})
}
