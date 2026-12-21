package collectors

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

func frame(stream byte, s string) []byte {
	b := []byte{stream, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(b[4:], uint32(len(s)))
	return append(b, s...)
}

func TestReadLogStream(t *testing.T) {
	var in bytes.Buffer
	in.Write(frame(1, "2025-12-21T09:00:00.123456789Z first line\n"))
	in.Write(frame(2, "2025-12-21T09:00:01Z an error\n2025-12-21T09:00:02Z second error\n"))
	in.Write(frame(1, "2025-12-21T09:00:03Z a line split "))
	in.Write(frame(2, "2025-12-21T09:00:04Z between\n"))
	in.Write(frame(1, "across frames\r\n"))
	in.Write(frame(1, "no timestamp here\n"))
	in.Write(frame(1, "2025-12-21T09:00:05Z unterminated"))
	var got []LogLine
	if err := readLogStream(&in, false, func(l LogLine) bool { got = append(got, l); return true }); err != nil {
		t.Fatal(err)
	}
	want := []struct {
		text   string
		stderr bool
		sec    int
	}{{"first line", false, 0}, {"an error", true, 1}, {"second error", true, 2}, {"between", true, 4},
		{"a line split across frames", false, 3}, {"no timestamp here", false, -1}, {"unterminated", false, 5}}
	if len(got) != len(want) {
		t.Fatalf("got %d lines: %+v", len(got), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Text != w.text || g.Stderr != w.stderr {
			t.Errorf("line %d: %+v, want %+v", i, g, w)
		}
		if w.sec >= 0 && !g.Time.Equal(time.Date(2025, 12, 21, 9, 0, w.sec, map[bool]int{true: 123456789}[i == 0], time.UTC)) {
			t.Errorf("line %d time %v", i, g.Time)
		}
		if w.sec < 0 && !g.Time.IsZero() {
			t.Errorf("line %d has a time", i)
		}
	}

	// a container with a terminal writes one raw stream
	got = nil
	raw := bytes.NewBufferString("2025-12-21T09:00:00Z tty one\r\n2025-12-21T09:00:01Z tty two\n")
	readLogStream(raw, true, func(l LogLine) bool { got = append(got, l); return true })
	if len(got) != 2 || got[1].Text != "tty two" || got[0].Text != "tty one" || got[0].Stderr {
		t.Fatalf("tty: %+v", got)
	}

	// the reader stops when told to
	got = nil
	in.Reset()
	for i := 0; i < 5; i++ {
		in.Write(frame(1, "2025-12-21T09:00:00Z x\n"))
	}
	readLogStream(&in, false, func(l LogLine) bool { got = append(got, l); return len(got) < 2 })
	if len(got) != 2 {
		t.Fatalf("read %d lines after stop", len(got))
	}
}
