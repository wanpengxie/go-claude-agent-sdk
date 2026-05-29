package claude

import (
	"bytes"
	"testing"
)

func TestDECResponderQueries(t *testing.T) {
	tests := []struct {
		name  string
		rows  uint16
		cols  uint16
		input []byte
		want  []byte
	}{
		{
			name:  "DA1 bare",
			rows:  40, cols: 120,
			input: []byte("\x1b[c"),
			want:  []byte("\x1b[?1;2c"),
		},
		{
			name:  "DA1 with explicit 0 parameter",
			rows:  40, cols: 120,
			input: []byte("\x1b[0c"),
			want:  []byte("\x1b[?1;2c"),
		},
		{
			name:  "DA2 bare",
			rows:  40, cols: 120,
			input: []byte("\x1b[>c"),
			want:  []byte("\x1b[>0;0;0c"),
		},
		{
			name:  "DA2 with explicit 0 parameter",
			rows:  40, cols: 120,
			input: []byte("\x1b[>0c"),
			want:  []byte("\x1b[>0;0;0c"),
		},
		{
			name:  "DSR cursor position",
			rows:  40, cols: 120,
			input: []byte("\x1b[6n"),
			want:  []byte("\x1b[1;1R"),
		},
		{
			name:  "XTVERSION bare",
			rows:  40, cols: 120,
			input: []byte("\x1b[>q"),
			want:  []byte("\x1bP>|claude-p\x1b\\"),
		},
		{
			name:  "XTVERSION with explicit 0 parameter",
			rows:  40, cols: 120,
			input: []byte("\x1b[>0q"),
			want:  []byte("\x1bP>|claude-p\x1b\\"),
		},
		{
			name:  "Window size 18t at default 40x120",
			rows:  40, cols: 120,
			input: []byte("\x1b[18t"),
			want:  []byte("\x1b[8;40;120t"),
		},
		{
			name:  "Window size 18t with custom rows/cols",
			rows:  24, cols: 80,
			input: []byte("\x1b[18t"),
			want:  []byte("\x1b[8;24;80t"),
		},
		{
			name:  "Window size 18t with large rows/cols",
			rows:  1000, cols: 65535,
			input: []byte("\x1b[18t"),
			want:  []byte("\x1b[8;1000;65535t"),
		},
		{
			name:  "Empty input produces no reply",
			rows:  40, cols: 120,
			input: nil,
			want:  nil,
		},
		{
			name:  "Plain text without ESC produces no reply",
			rows:  40, cols: 120,
			input: []byte("hello world, no escape sequences here"),
			want:  nil,
		},
		{
			name:  "Bare ESC followed by junk produces no reply",
			rows:  40, cols: 120,
			input: []byte("\x1bXhello"),
			want:  nil,
		},
		{
			name:  "Unknown CSI is dropped silently",
			rows:  40, cols: 120,
			input: []byte("\x1b[2J"), // clear screen — not recognised
			want:  nil,
		},
		{
			name:  "DA1 wrapped in surrounding text",
			rows:  40, cols: 120,
			input: []byte("noise before \x1b[c noise after"),
			want:  []byte("\x1b[?1;2c"),
		},
		{
			name:  "DSR with non-6 parameter does not reply",
			rows:  40, cols: 120,
			input: []byte("\x1b[5n"),
			want:  nil,
		},
		{
			name:  "Window-size query other than 18 is ignored",
			rows:  40, cols: 120,
			input: []byte("\x1b[14t"),
			want:  nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newDECResponder(tc.rows, tc.cols)
			got := r.Feed(tc.input)
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("reply mismatch\nwant: %q\ngot:  %q", tc.want, got)
			}
		})
	}
}

func TestDECResponderMultipleQueriesInOneChunk(t *testing.T) {
	r := newDECResponder(40, 120)
	// All five queries back-to-back in a single chunk, interleaved with
	// regular bytes that should be ignored.
	in := []byte("hi\x1b[cthere\x1b[>c.\x1b[6n!\x1b[>q?\x1b[18tEOF")
	got := r.Feed(in)
	want := []byte("\x1b[?1;2c" + "\x1b[>0;0;0c" + "\x1b[1;1R" + "\x1bP>|claude-p\x1b\\" + "\x1b[8;40;120t")
	if !bytes.Equal(got, want) {
		t.Fatalf("multi-query mismatch\nwant: %q\ngot:  %q", want, got)
	}
}

func TestDECResponderPartialCSISplit(t *testing.T) {
	t.Run("split after ESC", func(t *testing.T) {
		r := newDECResponder(40, 120)
		got1 := r.Feed([]byte("\x1b"))
		if len(got1) != 0 {
			t.Fatalf("expected no reply on first half, got %q", got1)
		}
		got2 := r.Feed([]byte("[c"))
		if !bytes.Equal(got2, []byte("\x1b[?1;2c")) {
			t.Fatalf("want DA1 reply after second half, got %q", got2)
		}
	})

	t.Run("split after ESC[", func(t *testing.T) {
		r := newDECResponder(40, 120)
		got1 := r.Feed([]byte("\x1b["))
		if len(got1) != 0 {
			t.Fatalf("expected no reply on first half, got %q", got1)
		}
		got2 := r.Feed([]byte("c"))
		if !bytes.Equal(got2, []byte("\x1b[?1;2c")) {
			t.Fatalf("want DA1 reply after second half, got %q", got2)
		}
	})

	t.Run("split inside parameters", func(t *testing.T) {
		r := newDECResponder(40, 120)
		got1 := r.Feed([]byte("\x1b[1"))
		if len(got1) != 0 {
			t.Fatalf("expected no reply on first half, got %q", got1)
		}
		got2 := r.Feed([]byte("8t"))
		if !bytes.Equal(got2, []byte("\x1b[8;40;120t")) {
			t.Fatalf("want 18t reply after second half, got %q", got2)
		}
	})

	t.Run("split after private marker", func(t *testing.T) {
		r := newDECResponder(40, 120)
		got1 := r.Feed([]byte("\x1b[>"))
		if len(got1) != 0 {
			t.Fatalf("expected no reply on first half, got %q", got1)
		}
		got2 := r.Feed([]byte("c"))
		if !bytes.Equal(got2, []byte("\x1b[>0;0;0c")) {
			t.Fatalf("want DA2 reply after second half, got %q", got2)
		}
	})

	t.Run("split with surrounding bytes", func(t *testing.T) {
		r := newDECResponder(40, 120)
		got1 := r.Feed([]byte("noise\x1b[6"))
		if len(got1) != 0 {
			t.Fatalf("expected no reply on first half, got %q", got1)
		}
		got2 := r.Feed([]byte("n more"))
		if !bytes.Equal(got2, []byte("\x1b[1;1R")) {
			t.Fatalf("want DSR reply after second half, got %q", got2)
		}
	})

	t.Run("three-way split", func(t *testing.T) {
		r := newDECResponder(40, 120)
		if got := r.Feed([]byte("\x1b")); len(got) != 0 {
			t.Fatalf("expected no reply on chunk 1, got %q", got)
		}
		if got := r.Feed([]byte("[>")); len(got) != 0 {
			t.Fatalf("expected no reply on chunk 2, got %q", got)
		}
		got3 := r.Feed([]byte("q"))
		if !bytes.Equal(got3, []byte("\x1bP>|claude-p\x1b\\")) {
			t.Fatalf("want XTVERSION reply after chunk 3, got %q", got3)
		}
	})
}

func TestDECResponderEmptyFeed(t *testing.T) {
	r := newDECResponder(40, 120)
	if got := r.Feed(nil); got != nil {
		t.Fatalf("want nil reply for nil input, got %q", got)
	}
	if got := r.Feed([]byte{}); got != nil {
		t.Fatalf("want nil reply for empty input, got %q", got)
	}
}

func TestDECResponderCustomRowsColsReflectedIn18t(t *testing.T) {
	cases := []struct {
		rows, cols uint16
		want       string
	}{
		{1, 1, "\x1b[8;1;1t"},
		{24, 80, "\x1b[8;24;80t"},
		{200, 500, "\x1b[8;200;500t"},
	}
	for _, c := range cases {
		r := newDECResponder(c.rows, c.cols)
		got := r.Feed([]byte("\x1b[18t"))
		if string(got) != c.want {
			t.Fatalf("rows=%d cols=%d: want %q, got %q", c.rows, c.cols, c.want, got)
		}
	}
}

func TestDECResponderStatefulAcrossManyFeeds(t *testing.T) {
	// Simulate a realistic boot probe where chunks arrive at arbitrary
	// boundaries. The DEC responder must accumulate the correct sequence
	// of replies across all calls.
	r := newDECResponder(40, 120)
	chunks := [][]byte{
		[]byte("\x1b[c"),     // DA1
		[]byte("\x1b[>"),     // partial DA2
		[]byte("c"),          // completes DA2
		[]byte("garbage\x1b"), // partial ESC at end
		[]byte("[6n"),        // completes DSR
		[]byte("\x1b[18"),    // partial 18t
		[]byte("t"),          // completes 18t
	}
	var combined []byte
	for _, c := range chunks {
		combined = append(combined, r.Feed(c)...)
	}
	want := []byte("\x1b[?1;2c" + "\x1b[>0;0;0c" + "\x1b[1;1R" + "\x1b[8;40;120t")
	if !bytes.Equal(combined, want) {
		t.Fatalf("stateful sequence mismatch\nwant: %q\ngot:  %q", want, combined)
	}
}
