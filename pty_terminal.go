package claude

import "strconv"

// decResponder is a stateless (across calls) scanner for the handful of
// DEC / XTerm capability queries that Ink (the React-for-terminals runtime
// Claude Code uses) emits at startup. Without responses the UI hangs
// forever waiting for a terminal it thinks is broken.
//
// Recognised sequences (input bytes after the leading ESC=0x1B):
//
//	DA1            CSI c    or CSI 0 c     reply ESC [ ? 1 ; 2 c
//	DA2            CSI > c  or CSI > 0 c   reply ESC [ > 0 ; 0 ; 0 c
//	DSR cursor pos CSI 6 n                 reply ESC [ 1 ; 1 R
//	XTVERSION      CSI > q  or CSI > 0 q   reply ESC P > | claude-p ESC \
//	Window size    CSI 1 8 t               reply ESC [ 8 ; Rows ; Cols t
//
// Bytes that don't match a recognised query are dropped. Sequences may be
// split across Feed calls; the responder buffers the trailing partial CSI
// (if any) and resumes parsing on the next Feed.
//
// Reply byte sequences match cp/src/terminal.zig (the Zig reference
// implementation) exactly; do not "improve" them without testing against
// real claude — Ink is picky.
type decResponder struct {
	Rows uint16
	Cols uint16

	// buf carries the trailing incomplete escape sequence (if any) from
	// the previous Feed call. It always begins with ESC (0x1B).
	buf []byte
}

// newDECResponder constructs a responder. rows/cols are reported in the
// reply to the "report window size in chars" (CSI 18 t) query.
func newDECResponder(rows, cols uint16) *decResponder {
	return &decResponder{Rows: rows, Cols: cols}
}

// Feed scans chunk and returns reply bytes to write back to the PTY master.
// If chunk ends in the middle of an escape sequence, the trailing partial
// sequence is buffered and parsed on the next Feed call.
func (r *decResponder) Feed(chunk []byte) []byte {
	if len(chunk) == 0 && len(r.buf) == 0 {
		return nil
	}

	// Prepend any leftover partial sequence from the prior call.
	var in []byte
	if len(r.buf) > 0 {
		in = make([]byte, 0, len(r.buf)+len(chunk))
		in = append(in, r.buf...)
		in = append(in, chunk...)
		r.buf = nil
	} else {
		in = chunk
	}

	var out []byte
	i := 0
	for i < len(in) {
		if in[i] != 0x1b {
			i++
			continue
		}
		// We are at an ESC. We need at least ESC + '[' + ... + final.
		if i+1 >= len(in) {
			// Partial: lone trailing ESC.
			r.buf = append(r.buf, in[i:]...)
			return out
		}
		if in[i+1] != '[' {
			// Not a CSI we care about. Skip the ESC and continue;
			// the next-byte will be re-scanned in case it itself is
			// an ESC. (Mirrors the Zig parser.)
			i++
			continue
		}

		// Parse: optional private-marker '>', parameter bytes 0x30..0x3F,
		// intermediate bytes 0x20..0x2F, final byte 0x40..0x7E.
		j := i + 2
		privateGT := false
		if j < len(in) && in[j] == '>' {
			privateGT = true
			j++
		}
		for j < len(in) && in[j] >= 0x30 && in[j] <= 0x3f {
			j++
		}
		for j < len(in) && in[j] >= 0x20 && in[j] <= 0x2f {
			j++
		}
		if j >= len(in) {
			// Sequence not yet terminated: buffer from i to end.
			r.buf = append(r.buf, in[i:]...)
			return out
		}

		final := in[j]
		paramStart := i + 2
		if privateGT {
			paramStart++
		}
		params := in[paramStart:j]

		switch final {
		case 'c':
			if privateGT {
				out = append(out, "\x1b[>0;0;0c"...)
			} else {
				out = append(out, "\x1b[?1;2c"...)
			}
		case 'n':
			if string(params) == "6" {
				out = append(out, "\x1b[1;1R"...)
			}
		case 'q':
			if privateGT {
				out = append(out, "\x1bP>|claude-p\x1b\\"...)
			}
		case 't':
			if string(params) == "18" {
				out = append(out, "\x1b[8;"...)
				out = strconv.AppendUint(out, uint64(r.Rows), 10)
				out = append(out, ';')
				out = strconv.AppendUint(out, uint64(r.Cols), 10)
				out = append(out, 't')
			}
		default:
			// Unknown final byte; drop.
		}

		i = j + 1
	}

	return out
}
