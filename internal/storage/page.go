package storage

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"sync"
)

const (
	recMagic   = 0x56504731 // "VPG1"
	kindValues = 0
	kindAgg    = 1
)

var (
	nan32      = float32(math.NaN())
	emptyPoint = Point{Min: nan32, Max: nan32, Sum: nan32}
	errCorrupt = errors.New("corrupt page record")
)

// Point is one stored sample. Tier 0 stores single values (Count==1), higher
// tiers store aggregates over Count samples, Anom of which were anomalous.
type Point struct {
	Min, Max, Sum float32
	Count, Anom   uint16
}

// page is a fixed window of N time-aligned slots for one series.
type page struct {
	start int64 // time of slot 0
	every int64
	n     int
	kind  byte
	vals  []float32
	bits  []uint64
	pts   []Point
	first int64 // first/last valid slot times (0 = none)
	last  int64
	dirty bool
}

func newPage(kind byte, start, every int64, n int) *page {
	p := &page{start: start, every: every, n: n, kind: kind}
	if kind == kindValues {
		p.vals = make([]float32, n)
		for i := range p.vals {
			p.vals[i] = nan32
		}
		p.bits = make([]uint64, (n+63)/64)
	} else {
		p.pts = make([]Point, n)
		for i := range p.pts {
			p.pts[i] = emptyPoint
		}
	}
	return p
}

func (p *page) end() int64 { return p.start + int64(p.n-1)*p.every }

func (p *page) slot(t int64) int {
	if t < p.start {
		return -1
	}
	i := int((t - p.start) / p.every)
	if i >= p.n {
		return -1
	}
	return i
}

func (p *page) mark(t int64) {
	if p.first == 0 || t < p.first {
		p.first = t
	}
	if t > p.last {
		p.last = t
	}
	p.dirty = true
}

func (p *page) setValue(t int64, v float32, anomalous bool) {
	i := p.slot(t)
	if i < 0 {
		return
	}
	p.vals[i] = v
	if anomalous {
		p.bits[i/64] |= 1 << (uint(i) % 64)
	} else {
		p.bits[i/64] &^= 1 << (uint(i) % 64)
	}
	p.mark(t)
}

func (p *page) addPoint(t int64, pt Point) {
	i := p.slot(t)
	if i < 0 {
		return
	}
	p.pts[i] = mergePoint(p.pts[i], pt)
	p.mark(t)
}

func mergePoint(a, b Point) Point {
	if a.Count == 0 {
		return b
	}
	if b.Count == 0 {
		return a
	}
	out := Point{Sum: a.Sum + b.Sum, Count: a.Count + b.Count, Anom: a.Anom + b.Anom, Min: a.Min, Max: a.Max}
	if b.Min < out.Min {
		out.Min = b.Min
	}
	if b.Max > out.Max {
		out.Max = b.Max
	}
	return out
}

// each calls fn for every valid slot with after < t <= before.
func (p *page) each(after, before int64, fn func(t int64, pt Point)) {
	from := 0
	if after >= p.start {
		from = int((after-p.start)/p.every) + 1
		if from < 0 {
			from = 0
		}
	}
	for i := from; i < p.n; i++ {
		t := p.start + int64(i)*p.every
		if t <= after {
			continue
		}
		if t > before {
			break
		}
		if p.kind == kindValues {
			v := p.vals[i]
			if v != v { // NaN
				continue
			}
			var a uint16
			if p.bits[i/64]&(1<<(uint(i)%64)) != 0 {
				a = 1
			}
			fn(t, Point{Min: v, Max: v, Sum: v, Count: 1, Anom: a})
		} else {
			pt := p.pts[i]
			if pt.Count == 0 {
				continue
			}
			fn(t, pt)
		}
	}
}

func (p *page) clone() *page {
	c := *p
	if p.vals != nil {
		c.vals = append([]float32(nil), p.vals...)
		c.bits = append([]uint64(nil), p.bits...)
	}
	if p.pts != nil {
		c.pts = append([]Point(nil), p.pts...)
	}
	return &c
}

// ---- encoding ----

func xorEncode(dst *bytes.Buffer, vals []float32) {
	var prev uint32
	var b [4]byte
	for _, v := range vals {
		bits := math.Float32bits(v)
		binary.LittleEndian.PutUint32(b[:], bits^prev)
		prev = bits
		dst.Write(b[:])
	}
}

func xorDecode(src []byte, n int) ([]float32, []byte, error) {
	if len(src) < 4*n {
		return nil, nil, errCorrupt
	}
	out := make([]float32, n)
	var prev uint32
	for i := 0; i < n; i++ {
		bits := binary.LittleEndian.Uint32(src[i*4:]) ^ prev
		prev = bits
		out[i] = math.Float32frombits(bits)
	}
	return out, src[4*n:], nil
}

func encodePayload(p *page) []byte {
	var raw bytes.Buffer
	if p.kind == kindValues {
		xorEncode(&raw, p.vals)
		var b [8]byte
		for _, w := range p.bits {
			binary.LittleEndian.PutUint64(b[:], w)
			raw.Write(b[:])
		}
	} else {
		mins := make([]float32, p.n)
		maxs := make([]float32, p.n)
		sums := make([]float32, p.n)
		for i, pt := range p.pts {
			mins[i], maxs[i], sums[i] = pt.Min, pt.Max, pt.Sum
		}
		xorEncode(&raw, mins)
		xorEncode(&raw, maxs)
		xorEncode(&raw, sums)
		var b [2]byte
		for _, pt := range p.pts {
			binary.LittleEndian.PutUint16(b[:], pt.Count)
			raw.Write(b[:])
		}
		for _, pt := range p.pts {
			binary.LittleEndian.PutUint16(b[:], pt.Anom)
			raw.Write(b[:])
		}
	}
	var out bytes.Buffer
	w := flateWriters.Get().(*flate.Writer)
	w.Reset(&out)
	w.Write(raw.Bytes())
	w.Close()
	flateWriters.Put(w)
	return out.Bytes()
}

// A flate writer holds about a megabyte of state and a reader tens of
// kilobytes: making one per page was a large part of what the agent
// allocated, so they are reused.
var (
	flateWriters = sync.Pool{New: func() any { w, _ := flate.NewWriter(nil, flate.BestSpeed); return w }}
	flateReaders sync.Pool
)

func inflate(payload []byte) ([]byte, error) {
	src := bytes.NewReader(payload)
	r, _ := flateReaders.Get().(io.ReadCloser)
	if r == nil {
		r = flate.NewReader(src)
	} else {
		r.(flate.Resetter).Reset(src, nil)
	}
	raw, err := io.ReadAll(r)
	flateReaders.Put(r)
	return raw, err
}

func decodePayload(p *page, payload []byte) error {
	raw, err := inflate(payload)
	if err != nil {
		return err
	}
	if p.kind == kindValues {
		vals, rest, err := xorDecode(raw, p.n)
		if err != nil {
			return err
		}
		words := (p.n + 63) / 64
		if len(rest) < words*8 {
			return errCorrupt
		}
		p.vals = vals
		p.bits = make([]uint64, words)
		for i := range p.bits {
			p.bits[i] = binary.LittleEndian.Uint64(rest[i*8:])
		}
		return nil
	}
	mins, rest, err := xorDecode(raw, p.n)
	if err != nil {
		return err
	}
	maxs, rest, err := xorDecode(rest, p.n)
	if err != nil {
		return err
	}
	sums, rest, err := xorDecode(rest, p.n)
	if err != nil {
		return err
	}
	if len(rest) < 4*p.n {
		return errCorrupt
	}
	p.pts = make([]Point, p.n)
	for i := range p.pts {
		p.pts[i] = Point{
			Min: mins[i], Max: maxs[i], Sum: sums[i],
			Count: binary.LittleEndian.Uint16(rest[i*2:]),
			Anom:  binary.LittleEndian.Uint16(rest[2*p.n+i*2:]),
		}
	}
	return nil
}

// record layout:
// magic u32 | keylen u16 | key | start i64 | every u32 | n u16 | kind u8 |
// first i64 | last i64 | plen u32 | payload | crc32(payload) u32
type recHeader struct {
	key         string
	start       int64
	every       int64
	n           int
	kind        byte
	first, last int64
	plen        int
}

const fixedHdr = 4 + 2 + 8 + 4 + 2 + 1 + 8 + 8 + 4

func encodeRecord(key string, p *page) []byte {
	payload := encodePayload(p)
	buf := make([]byte, 0, fixedHdr+len(key)+len(payload)+4)
	buf = binary.LittleEndian.AppendUint32(buf, recMagic)
	buf = binary.LittleEndian.AppendUint16(buf, uint16(len(key)))
	buf = append(buf, key...)
	buf = binary.LittleEndian.AppendUint64(buf, uint64(p.start))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(p.every))
	buf = binary.LittleEndian.AppendUint16(buf, uint16(p.n))
	buf = append(buf, p.kind)
	buf = binary.LittleEndian.AppendUint64(buf, uint64(p.first))
	buf = binary.LittleEndian.AppendUint64(buf, uint64(p.last))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(payload)))
	buf = append(buf, payload...)
	buf = binary.LittleEndian.AppendUint32(buf, crc32.ChecksumIEEE(payload))
	return buf
}

// readHeader parses a record header from r. Returns header and bytes consumed.
func readHeader(r io.Reader) (recHeader, int, error) {
	var h recHeader
	var b [8]byte
	if _, err := io.ReadFull(r, b[:6]); err != nil {
		return h, 0, err
	}
	if binary.LittleEndian.Uint32(b[:4]) != recMagic {
		return h, 0, errCorrupt
	}
	kl := int(binary.LittleEndian.Uint16(b[4:6]))
	kb := make([]byte, kl)
	if _, err := io.ReadFull(r, kb); err != nil {
		return h, 0, err
	}
	rest := make([]byte, 8+4+2+1+8+8+4)
	if _, err := io.ReadFull(r, rest); err != nil {
		return h, 0, err
	}
	h.key = string(kb)
	h.start = int64(binary.LittleEndian.Uint64(rest[0:]))
	h.every = int64(binary.LittleEndian.Uint32(rest[8:]))
	h.n = int(binary.LittleEndian.Uint16(rest[12:]))
	h.kind = rest[14]
	h.first = int64(binary.LittleEndian.Uint64(rest[15:]))
	h.last = int64(binary.LittleEndian.Uint64(rest[23:]))
	h.plen = int(binary.LittleEndian.Uint32(rest[31:]))
	if h.every <= 0 || h.n <= 0 || h.plen < 0 || h.plen > 64<<20 {
		return h, 0, errCorrupt
	}
	return h, fixedHdr + kl, nil
}

func decodeRecord(buf []byte) (string, *page, error) {
	h, hl, err := readHeader(bytes.NewReader(buf))
	if err != nil {
		return "", nil, err
	}
	if len(buf) < hl+h.plen+4 {
		return "", nil, errCorrupt
	}
	payload := buf[hl : hl+h.plen]
	if crc32.ChecksumIEEE(payload) != binary.LittleEndian.Uint32(buf[hl+h.plen:]) {
		return "", nil, errCorrupt
	}
	p := &page{start: h.start, every: h.every, n: h.n, kind: h.kind, first: h.first, last: h.last}
	if err := decodePayload(p, payload); err != nil {
		return "", nil, err
	}
	return h.key, p, nil
}
