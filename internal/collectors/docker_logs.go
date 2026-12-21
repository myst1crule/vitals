package collectors

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Container logs through the Docker (or Podman) API. Docker keeps them in
// its own data directory, which differs between systems (a NAS often has it
// on a data volume), and its API reads every logging driver that keeps logs
// (json-file, local, journald, and the others through dual logging).

// Container is a container the Docker API lists.
type Container struct {
	ID    string
	Name  string
	Image string
	State string
}

// Containers lists the containers, running or not, by name; nil when no
// Docker API is reachable.
func Containers() []Container {
	m := sharedDocker.containers()
	if m == nil {
		return nil
	}
	out := make([]Container, 0, len(m))
	for _, c := range m {
		out = append(out, Container(c))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// LogOptions selects the log lines of a container: from Since to Until
// (zero: no bound), and only the last Tail lines before those bounds are
// applied (0: all lines). Docker applies Tail first, then Since and Until.
type LogOptions struct {
	Since, Until time.Time
	Tail         int
}

// LogLine is one line a container wrote, with the time Docker received it.
type LogLine struct {
	Time   time.Time
	Stderr bool
	Text   string
}

// ContainerLogs calls fn with the log lines of a container, oldest first,
// until fn returns false.
func ContainerLogs(ctx context.Context, id string, o LogOptions, fn func(LogLine) bool) error {
	d := sharedDocker
	if !d.available() {
		return fmt.Errorf("no Docker API at %s", d.sock)
	}
	tty, err := d.tty(ctx, id)
	if err != nil {
		return err
	}
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}}
	if !o.Since.IsZero() {
		q.Set("since", unixArg(o.Since))
	}
	if !o.Until.IsZero() {
		q.Set("until", unixArg(o.Until))
	}
	if o.Tail > 0 {
		q.Set("tail", strconv.Itoa(o.Tail))
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://docker/containers/"+url.PathEscape(id)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := d.stream.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return apiError(resp)
	}
	return readLogStream(resp.Body, tty, fn)
}

func unixArg(t time.Time) string {
	return strconv.FormatInt(t.Unix(), 10) + "." + fmt.Sprintf("%09d", t.Nanosecond())
}

func apiError(resp *http.Response) error {
	var e struct{ Message string }
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if json.Unmarshal(b, &e) == nil && e.Message != "" {
		return fmt.Errorf("docker: %s", e.Message)
	}
	return fmt.Errorf("docker: %s", resp.Status)
}

// tty says whether a container has a terminal: its logs are then one raw
// stream instead of stdout and stderr frames.
func (d *dockerClient) tty(ctx context.Context, id string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://docker/containers/"+url.PathEscape(id)+"/json", nil)
	if err != nil {
		return false, err
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false, apiError(resp)
	}
	var c struct{ Config struct{ Tty bool } }
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil {
		return false, err
	}
	return c.Config.Tty, nil
}

// readLogStream splits Docker's log stream into lines. Without a terminal
// the stream is a series of frames: 1 byte for the stream (1 stdout, 2
// stderr), 3 zero bytes, a 4-byte big-endian length, then that many bytes.
// Each line starts with the RFC 3339 time Docker added (timestamps=1).
func readLogStream(r io.Reader, tty bool, fn func(LogLine) bool) error {
	var partial [3][]byte // an unfinished line of each stream
	emit := func(stream byte, b []byte) bool {
		for len(b) > 0 {
			i := bytes.IndexByte(b, '\n')
			if i < 0 {
				partial[stream] = append(partial[stream], b...)
				if len(partial[stream]) > 1<<20 { // a line over 1 MiB: pass it on in pieces
					l := partial[stream]
					partial[stream] = nil
					if !fn(parseLogLine(l, stream == 2)) {
						return false
					}
				}
				return true
			}
			line := b[:i]
			if len(partial[stream]) > 0 {
				line = append(partial[stream], line...)
				partial[stream] = nil
			}
			b = b[i+1:]
			if len(line) > 0 && !fn(parseLogLine(line, stream == 2)) {
				return false
			}
		}
		return true
	}
	buf := make([]byte, 32*1024)
	if tty {
		for {
			n, err := r.Read(buf)
			if n > 0 && !emit(1, buf[:n]) {
				return nil
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
		}
	} else {
		var hdr [8]byte
		for {
			if _, err := io.ReadFull(r, hdr[:]); err != nil {
				if err == io.EOF || err == io.ErrUnexpectedEOF {
					break
				}
				return err
			}
			stream := hdr[0]
			if stream > 2 {
				stream = 1
			}
			size := int(hdr[4])<<24 | int(hdr[5])<<16 | int(hdr[6])<<8 | int(hdr[7])
			for size > 0 {
				n := min(size, len(buf))
				if _, err := io.ReadFull(r, buf[:n]); err != nil {
					return nil // the stream ended mid-frame
				}
				size -= n
				if !emit(stream, buf[:n]) {
					return nil
				}
			}
		}
	}
	for s, l := range partial {
		if len(l) > 0 && !fn(parseLogLine(l, s == 2)) {
			return nil
		}
	}
	return nil
}

func parseLogLine(b []byte, stderr bool) LogLine {
	s := strings.TrimRight(string(b), "\r")
	l := LogLine{Stderr: stderr, Text: s}
	if ts, rest, ok := strings.Cut(s, " "); ok {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			l.Time, l.Text = t, rest
		}
	}
	return l
}
