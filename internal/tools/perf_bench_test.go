package tools

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func BenchmarkHTMLToMarkdownScriptHeavy(b *testing.B) {
	var sb strings.Builder
	sb.WriteString("<html><head><title>Doc</title>")
	sb.WriteString("<style>")
	sb.WriteString(strings.Repeat("body { color: #111; margin: 0; padding: 0; }\n", 2000))
	sb.WriteString("</style>")
	sb.WriteString("<script>")
	sb.WriteString(strings.Repeat("var x = function(a, b) { return a + b; };\n", 4000))
	sb.WriteString("</script></head><body><main><h1>Hello</h1>")
	for i := range 50 {
		sb.WriteString(fmt.Sprintf("<p class=\"p\">Paragraph %d with <a href=\"https://example.com/%d\">link</a> and <code>code</code>.</p>", i, i))
	}
	sb.WriteString("<script>")
	sb.WriteString(strings.Repeat("console.log('bundle payload chunk');\n", 4000))
	sb.WriteString("</script></main></body></html>")
	doc := sb.String()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		out := htmlToMarkdown(doc)
		if !strings.Contains(out, "# Hello") {
			b.Fatalf("unexpected output: %q", out[:min(len(out), 80)])
		}
	}
}

func BenchmarkBashOutputSink16MiB(b *testing.B) {
	chunk := bytes.Repeat([]byte("2026-12-12 INFO worker processing record id=12345 status=ok elapsed=1.2ms\n"), 512)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sink := newBashOutputSink()
		for range 440 { // ~16 MiB
			_, _ = sink.Write(chunk)
		}
		_ = sink.Close()
		if sink.lines == 0 {
			b.Fatal("expected lines")
		}
	}
}

func BenchmarkEditClosestRegionLarge(b *testing.B) {
	var fileSB strings.Builder
	for i := range 3000 {
		if i%5 == 0 {
			fileSB.WriteString("\n")
		} else {
			fileSB.WriteString(fmt.Sprintf("\tfmt.Println(\"line %d value %d\")\n", i, i%97))
		}
	}
	content := fileSB.String()
	var oldSB strings.Builder
	for i := range 80 {
		if i%5 == 0 {
			oldSB.WriteString("\n")
		} else {
			oldSB.WriteString(fmt.Sprintf("\tfmt.Println(\"line %d value %d\")\n", 1500+i, (1500+i)%97))
		}
	}
	oldText := oldSB.String() + "\t// mismatch tail\n"

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		got := editClosestRegion(content, oldText)
		if !strings.Contains(got, "closest match") && !strings.Contains(got, "line") {
			b.Fatalf("unexpected: %q", got)
		}
	}
}
