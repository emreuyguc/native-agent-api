package httpapi

import (
	"slices"
	"testing"

	"github.com/emreuyguc/native-agent-api/internal/run"
)

type recordingSink struct{ log []string }

func (r *recordingSink) begin() error             { r.log = append(r.log, "begin"); return nil }
func (r *recordingSink) delta(text string) error  { r.log = append(r.log, "+"+text); return nil }
func (r *recordingSink) end(message string) error { r.log = append(r.log, "="+message); return nil }

// TestAnswerReaderFillsGaps: a slow reader misses partials; the text it gets is still complete
// and in order.
func TestAnswerReaderFillsGaps(t *testing.T) {
	t.Parallel()
	sink := &recordingSink{}
	reader := &answerReader{sink: sink}
	for _, event := range []run.Event{
		{Type: run.EventPartial, Text: "one ", Offset: 0},
		{Type: run.EventPartial, Text: "three", Offset: 8}, // "two " at 4 was missed.
		{Type: run.EventAgent, Text: "one two three"},
		{Type: run.EventPartial, Text: "tail", Offset: 5}, // The start was missed.
		{Type: run.EventAgent},                            // A tool event without text.
		{Type: run.EventAgent, Text: "full tail"},
	} {
		if err := reader.event(event); err != nil {
			t.Fatal(err)
		}
	}
	if err := reader.finish("ignored: there were messages"); err != nil {
		t.Fatal(err)
	}
	want := []string{"begin", "+one ", "+two three", "=one two three", "begin", "+full tail", "=full tail"}
	if !slices.Equal(sink.log, want) {
		t.Fatalf("got %q, want %q", sink.log, want)
	}

	sink = &recordingSink{}
	reader = &answerReader{sink: sink}
	if err := reader.finish("only a result"); err != nil || !slices.Equal(sink.log, []string{"begin", "+only a result", "=only a result"}) {
		t.Fatalf("result only: %q %v", sink.log, err)
	}
}

func TestIgnoredHeaderIsBounded(t *testing.T) {
	t.Parallel()
	names := []string{"top_p", "bad\r\nX-Evil: 1", "a b", "seed"}
	if got := ignoredHeader(names); got != "seed, top_p" {
		t.Fatalf("got %q", got)
	}
	many := make([]string, 100)
	for i := range many {
		many[i] = "field"
	}
	if got := ignoredHeader(many); len(got) != maxIgnoredNames*len("field, ")-2 {
		t.Fatalf("header has %d bytes", len(got))
	}
}
