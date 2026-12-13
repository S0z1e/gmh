package lsp

import (
	"bufio"
	"strings"
	"testing"
)

func TestReadFrameRejectsOversizedContentLengthAndHeaders(t *testing.T) {
	// Huge Content-Length must fail cleanly without attempting a huge allocation.
	huge := "Content-Length: 999999999999\r\n\r\n"
	if _, err := readFrame(bufio.NewReader(strings.NewReader(huge))); err == nil {
		t.Fatal("expected error for oversized Content-Length")
	}
	// Excessive header lines must fail cleanly.
	var hdrs strings.Builder
	for i := 0; i < maxLSPHeaderLines+5; i++ {
		hdrs.WriteString("X-Spam: a\r\n")
	}
	hdrs.WriteString("Content-Length: 2\r\n\r\n{}")
	if _, err := readFrame(bufio.NewReader(strings.NewReader(hdrs.String()))); err == nil {
		t.Fatal("expected error for excessive LSP headers")
	}
}
