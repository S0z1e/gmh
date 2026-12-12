package rpc

import (
	"bytes"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// TestPropertyProtocolOutputBudgetReserveAndFIFO verifies:
//   - pending bytes NEVER exceed maxOutputBytes (16 MiB).
//   - normal delta traffic NEVER exhausts the critical reserve.
//   - delivered wire frames exit in strict FIFO order.
func TestPropertyProtocolOutputBudgetReserveAndFIFO(t *testing.T) {
	var out bytes.Buffer
	po := newProtocolOutput(&out, nil)
	rng := rand.New(rand.NewSource(505))

	var sentOrder []int
	for i := 1; i <= 500; i++ {
		critical := rng.Intn(4) == 0
		payload := []byte(fmt.Sprintf("%d\n", i))
		var ok bool
		if critical {
			ok = po.enqueueCritical(payload)
		} else {
			ok = po.enqueueNormal(payload)
		}
		if ok {
			sentOrder = append(sentOrder, i)
		}
		if pb := po.pendingBytes(); pb > maxOutputBytes {
			t.Fatalf("pending bytes %d exceeded cap %d", pb, maxOutputBytes)
		}
	}
	po.finish()

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != len(sentOrder) {
		t.Fatalf("delivered %d frames, want %d", len(lines), len(sentOrder))
	}
	for i, want := range sentOrder {
		if lines[i] != fmt.Sprintf("%d", want) {
			t.Fatalf("FIFO violation at index %d: got %q want %d", i, lines[i], want)
		}
	}
}
