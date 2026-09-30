// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !nethttpomithttp2

package http

import (
	"bytes"
	"io"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2/hpack"
)

// Issue 78476: a SETTINGS_MAX_FRAME_SIZE of 0 from the server must not cause
// the HTTP/2 client to loop forever writing empty frames.
func TestTransportHTTP2ZeroMaxFrameSize(t *testing.T) {
	cli, srv := net.Pipe()
	defer cli.Close()
	defer srv.Close()

	sentSettings := make(chan struct{})
	go func() {
		preface := make([]byte, len(http2ClientPreface))
		if _, err := io.ReadFull(srv, preface); err != nil {
			return
		}
		fr := http2NewFramer(srv, srv)
		go func() {
			defer close(sentSettings)
			fr.WriteSettings(http2Setting{ID: http2SettingMaxFrameSize, Val: 0})
		}()
		for {
			if _, err := fr.ReadFrame(); err != nil {
				return
			}
		}
	}()

	tr := &http2Transport{}
	cc, err := tr.NewClientConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	<-sentSettings

	errc := make(chan error, 1)
	go func() {
		req, _ := NewRequest("POST", "https://dummy.tld/", strings.NewReader("body"))
		res, err := cc.RoundTrip(req)
		if err == nil {
			res.Body.Close()
		}
		errc <- err
	}()
	select {
	case err := <-errc:
		if err == nil {
			t.Fatal("RoundTrip succeeded; want error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("RoundTrip hung after SETTINGS_MAX_FRAME_SIZE=0")
	}
}

// The tests below use http2TestPeer, a minimal frame-level harness for the
// bundled HTTP/2 client and server: Go 1.23 lacks the synctest-based helpers
// that the upstream tests for these fixes use.

// http2TestFrame is a copy of a frame read by an http2TestPeer.
// A Framer reuses its buffers, so frames are copied as they are read.
type http2TestFrame struct {
	http2FrameHeader
	data      []byte              // DATA payload
	fields    []hpack.HeaderField // decoded HEADERS block
	truncated bool                // HEADERS block exceeded the header list size
	errCode   http2ErrCode        // RST_STREAM or GOAWAY
	increment uint32              // WINDOW_UPDATE
}

// http2TestPeer is the far end of an HTTP/2 connection over net.Pipe, driven
// frame by frame by a test: the server for an http2ClientConn, or the client
// for an http2Server.
//
// A goroutine reads frames as they arrive, so the peer under test never
// blocks writing to the pipe.
type http2TestPeer struct {
	t      *testing.T
	nc     net.Conn
	fr     *http2Framer
	frames chan *http2TestFrame
	hbuf   bytes.Buffer
	henc   *hpack.Encoder

	// readMu is held while reads from nc are paused.
	// Lock it to stop reading frames, leaving the peer under test blocked
	// writing to the pipe.
	readMu sync.Mutex
}

type http2TestPeerReader struct{ p *http2TestPeer }

func (r http2TestPeerReader) Read(b []byte) (int, error) {
	r.p.readMu.Lock()
	r.p.readMu.Unlock()
	return r.p.nc.Read(b)
}

func newHTTP2TestPeer(t *testing.T, nc net.Conn, readPreface bool) *http2TestPeer {
	p := &http2TestPeer{
		t:      t,
		nc:     nc,
		frames: make(chan *http2TestFrame, 1000),
	}
	p.fr = http2NewFramer(nc, http2TestPeerReader{p})
	p.fr.ReadMetaHeaders = hpack.NewDecoder(http2initialHeaderTableSize, nil)
	p.henc = hpack.NewEncoder(&p.hbuf)
	t.Cleanup(func() { nc.Close() })
	go p.readFrames(readPreface)
	return p
}

func (p *http2TestPeer) readFrames(readPreface bool) {
	defer close(p.frames)
	if readPreface {
		buf := make([]byte, len(http2ClientPreface))
		if _, err := io.ReadFull(p.nc, buf); err != nil {
			return
		}
	}
	for {
		f, err := p.fr.ReadFrame()
		if err != nil {
			return
		}
		tf := &http2TestFrame{http2FrameHeader: f.Header()}
		switch f := f.(type) {
		case *http2DataFrame:
			tf.data = bytes.Clone(f.Data())
		case *http2MetaHeadersFrame:
			tf.fields = f.Fields
			tf.truncated = f.Truncated
		case *http2RSTStreamFrame:
			tf.errCode = f.ErrCode
		case *http2GoAwayFrame:
			tf.errCode = f.ErrCode
		case *http2WindowUpdateFrame:
			tf.increment = f.Increment
		}
		p.frames <- tf
	}
}

// readFrame returns the next frame read from the connection,
// or nil if the connection has been closed.
func (p *http2TestPeer) readFrame() *http2TestFrame {
	p.t.Helper()
	select {
	case f := <-p.frames:
		return f
	case <-time.After(10 * time.Second):
		p.t.Fatal("timed out waiting for a frame")
	}
	return nil
}

// wantFrame reads frames until one of type typ on stream streamID arrives,
// discarding any others, and returns it.
func (p *http2TestPeer) wantFrame(typ http2FrameType, streamID uint32) *http2TestFrame {
	p.t.Helper()
	for {
		f := p.readFrame()
		if f == nil {
			p.t.Fatalf("connection closed while waiting for %v frame on stream %v", typ, streamID)
		}
		if f.Type == typ && f.StreamID == streamID {
			return f
		}
	}
}

// sync sends a PING and waits for the peer under test to acknowledge it.
// It returns the frames read before the acknowledgement. Since both ends
// process frames in order, everything written before the PING has been
// processed when sync returns.
func (p *http2TestPeer) sync() []*http2TestFrame {
	p.t.Helper()
	if err := p.fr.WritePing(false, [8]byte{'s', 'y', 'n', 'c'}); err != nil {
		p.t.Fatal(err)
	}
	var frames []*http2TestFrame
	for {
		f := p.readFrame()
		if f == nil {
			p.t.Fatal("connection closed while waiting for PING ack")
		}
		if f.Type == http2FramePing && f.Flags.Has(http2FlagPingAck) {
			return frames
		}
		frames = append(frames, f)
	}
}

// encodeHeaders returns an HPACK-encoded block of the key/value pairs kv.
func (p *http2TestPeer) encodeHeaders(kv ...string) []byte {
	p.hbuf.Reset()
	for i := 0; i < len(kv); i += 2 {
		p.henc.WriteField(hpack.HeaderField{Name: kv[i], Value: kv[i+1]})
	}
	return bytes.Clone(p.hbuf.Bytes())
}

// newHTTP2ClientTester returns an http2ClientConn whose server is the
// returned http2TestPeer, after both have exchanged SETTINGS.
func newHTTP2ClientTester(t *testing.T) (*http2TestPeer, *http2ClientConn) {
	cli, srv := net.Pipe()
	t.Cleanup(func() { cli.Close() })
	p := newHTTP2TestPeer(t, srv, true)
	cc, err := (&http2Transport{}).NewClientConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.fr.WriteSettings(); err != nil {
		t.Fatal(err)
	}
	p.sync()
	return p, cc
}

type http2TestRoundTrip struct {
	res *Response
	err error
}

// http2StartRoundTrip starts cc.RoundTrip(req) and returns a channel for its
// result.
func http2StartRoundTrip(cc *http2ClientConn, req *Request) <-chan http2TestRoundTrip {
	c := make(chan http2TestRoundTrip, 1)
	go func() {
		res, err := cc.RoundTrip(req)
		c <- http2TestRoundTrip{res, err}
	}()
	return c
}

func (p *http2TestPeer) wantRoundTrip(c <-chan http2TestRoundTrip) *Response {
	p.t.Helper()
	select {
	case rt := <-c:
		if rt.err != nil {
			p.t.Fatalf("RoundTrip: %v", rt.err)
		}
		p.t.Cleanup(func() { rt.res.Body.Close() })
		return rt.res
	case <-time.After(10 * time.Second):
		p.t.Fatal("timed out waiting for RoundTrip")
	}
	return nil
}

// TestTransportHTTP2ResponseContentLength checks that a Content-Length we
// cannot validate is dropped from the response rather than passed on to the
// caller, who may be forwarding it to an HTTP/1 endpoint.
func TestTransportHTTP2ResponseContentLength(t *testing.T) {
	for _, tt := range []struct {
		name     string
		clValues []string
		wantLen  int // -1 means the header is expected to be dropped.
	}{
		{"single value", []string{"3"}, 3},
		{"identical duplicate values", []string{"3", "3", "3"}, 3},
		{"different duplicate values", []string{"3", "1", "3"}, -1},
		{"extraneous whitespace", []string{" 3"}, -1},
		{"identical duplicate values with extraneous whitespace", []string{"3", "3", " 3"}, -1},
		{"plus sign", []string{"+3"}, -1},
		{"non-numeric", []string{"abc"}, -1},
		{"empty value", []string{""}, -1},
		{"no header", nil, -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, cc := newHTTP2ClientTester(t)
			req, _ := NewRequest("GET", "https://dummy.tld/", nil)
			rtc := http2StartRoundTrip(cc, req)
			p.wantFrame(http2FrameHeaders, 1)

			headers := []string{":status", "200"}
			for _, v := range tt.clValues {
				headers = append(headers, "content-length", v)
			}
			p.fr.WriteHeaders(http2HeadersFrameParam{
				StreamID:      1,
				EndHeaders:    true,
				BlockFragment: p.encodeHeaders(headers...),
			})
			body := bytes.Repeat([]byte("a"), max(tt.wantLen, 1))
			p.fr.WriteData(1, true, body)

			res := p.wantRoundTrip(rtc)
			if got, err := io.ReadAll(res.Body); err != nil || !bytes.Equal(got, body) {
				t.Errorf("body = %q, %v; want %q", got, err, body)
			}
			if res.ContentLength != int64(tt.wantLen) {
				t.Errorf("ContentLength = %d, want %d", res.ContentLength, tt.wantLen)
			}
			var wantHeader []string
			if tt.wantLen >= 0 {
				wantHeader = []string{strconv.Itoa(tt.wantLen)}
			}
			if got := res.Header["Content-Length"]; !slices.Equal(got, wantHeader) {
				t.Errorf("Header[%q] = %q, want %q", "Content-Length", got, wantHeader)
			}
		})
	}
}

// TestTransportHTTP2ResponseConnHeaders checks that connection-specific
// headers, which are not valid in HTTP/2 and which an HTTP/1 endpoint may use
// for framing, are dropped from the response.
func TestTransportHTTP2ResponseConnHeaders(t *testing.T) {
	for _, tt := range []struct {
		name       string
		fields     []string
		wantHeader Header
	}{
		{"unaffected header", []string{"content-type", "text/plain"}, Header{"Content-Type": {"text/plain"}}},
		{"transfer-encoding", []string{"transfer-encoding", "chunked"}, Header{}},
		{"transfer-encoding alongside content-length", []string{"content-length", "-1", "transfer-encoding", "chunked"}, Header{}},
		{"connection and keep-alive", []string{"connection", "keep-alive", "keep-alive", "timeout=5"}, Header{}},
		{"proxy-connection", []string{"proxy-connection", "keep-alive"}, Header{}},
		{"upgrade", []string{"upgrade", "websocket"}, Header{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, cc := newHTTP2ClientTester(t)
			req, _ := NewRequest("GET", "https://dummy.tld/", nil)
			rtc := http2StartRoundTrip(cc, req)
			p.wantFrame(http2FrameHeaders, 1)

			headers := append([]string{":status", "200"}, tt.fields...)
			p.fr.WriteHeaders(http2HeadersFrameParam{
				StreamID:      1,
				EndHeaders:    true,
				BlockFragment: p.encodeHeaders(headers...),
			})
			p.fr.WriteData(1, true, []byte("body"))

			res := p.wantRoundTrip(rtc)
			if got, err := io.ReadAll(res.Body); err != nil || string(got) != "body" {
				t.Errorf("body = %q, %v; want %q", got, err, "body")
			}
			if !maps.EqualFunc(res.Header, tt.wantHeader, slices.Equal) {
				t.Errorf("Header = %q, want %q", res.Header, tt.wantHeader)
			}
		})
	}
}

// newHTTP2ServerTester starts an http2Server serving h on a connection whose
// client is the returned http2TestPeer, after both have exchanged SETTINGS.
func newHTTP2ServerTester(t *testing.T, s *http2Server, h Handler) *http2TestPeer {
	if s == nil {
		s = &http2Server{}
	}
	cli, srv := net.Pipe()
	t.Cleanup(func() { srv.Close() })
	p := newHTTP2TestPeer(t, cli, false)
	go s.ServeConn(srv, &http2ServeConnOpts{Handler: h})
	if _, err := io.WriteString(cli, http2ClientPreface); err != nil {
		t.Fatal(err)
	}
	if err := p.fr.WriteSettings(); err != nil {
		t.Fatal(err)
	}
	p.wantFrame(http2FrameSettings, 0)
	if err := p.fr.WriteSettingsAck(); err != nil {
		t.Fatal(err)
	}
	p.sync()
	return p
}

// writeRequestHeaders opens a stream with a POST request.
func (p *http2TestPeer) writeRequestHeaders(streamID uint32, endStream bool) {
	p.t.Helper()
	err := p.fr.WriteHeaders(http2HeadersFrameParam{
		StreamID:      streamID,
		EndStream:     endStream,
		EndHeaders:    true,
		BlockFragment: p.encodeHeaders(":method", "POST", ":scheme", "https", ":path", "/", ":authority", "example.tld"),
	})
	if err != nil {
		p.t.Fatal(err)
	}
}

// connWindowUpdates returns the sum of the connection-level WINDOW_UPDATE
// increments in frames.
func http2ConnWindowUpdates(frames []*http2TestFrame) (sum int) {
	for _, f := range frames {
		if f.Type == http2FrameWindowUpdate && f.StreamID == 0 {
			sum += int(f.increment)
		}
	}
	return sum
}

// TestMetaFrameHTTP2TrailerDeclaration checks that the fields declared in a
// Trailer header count against the max header list size, since each of them
// becomes an entry in Request.Trailer.
func TestMetaFrameHTTP2TrailerDeclaration(t *testing.T) {
	// A Trailer declaration of 20 fields: ~250 bytes on the wire, but ~900
	// bytes by our accounting since we add 32 bytes for each entry in
	// Request.Trailer.
	var names []string
	for i := range 20 {
		names = append(names, "x-trailer-"+strconv.Itoa(i))
	}
	decl := strings.Join(names, ",")

	for _, tt := range []struct {
		maxHeaderListSize uint32
		wantTruncated     bool
	}{
		{1024, false},
		{512, true},
	} {
		var buf bytes.Buffer
		var hbuf bytes.Buffer
		henc := hpack.NewEncoder(&hbuf)
		for _, kv := range [][2]string{{":method", "GET"}, {":path", "/"}, {"trailer", decl}} {
			henc.WriteField(hpack.HeaderField{Name: kv[0], Value: kv[1]})
		}
		fr := http2NewFramer(&buf, &buf)
		fr.WriteHeaders(http2HeadersFrameParam{
			StreamID:      1,
			EndHeaders:    true,
			BlockFragment: hbuf.Bytes(),
		})
		fr.ReadMetaHeaders = hpack.NewDecoder(http2initialHeaderTableSize, nil)
		fr.MaxHeaderListSize = tt.maxHeaderListSize
		f, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("maxHeaderListSize=%v: ReadFrame: %v", tt.maxHeaderListSize, err)
		}
		mh := f.(*http2MetaHeadersFrame)
		if mh.Truncated != tt.wantTruncated {
			t.Errorf("maxHeaderListSize=%v: Truncated = %v, want %v", tt.maxHeaderListSize, mh.Truncated, tt.wantTruncated)
		}
		if got := mh.Fields[len(mh.Fields)-1].Name == "trailer"; got == tt.wantTruncated {
			t.Errorf("maxHeaderListSize=%v: got fields %v", tt.maxHeaderListSize, mh.Fields)
		}
	}
}

// TestServerHTTP2ResetStreamUnreadBody checks that the server returns
// connection-level flow control for request body data buffered on a reset
// stream exactly once.
func TestServerHTTP2ResetStreamUnreadBody(t *testing.T) {
	const size = http2inflowMinRefresh

	t.Run("read_after_reset", func(t *testing.T) {
		readc := make(chan struct{})
		readDone := make(chan struct{})
		exitc := make(chan struct{})
		p := newHTTP2ServerTester(t, nil, HandlerFunc(func(w ResponseWriter, r *Request) {
			<-readc
			io.ReadAll(r.Body)
			close(readDone)
			<-exitc
		}))
		p.writeRequestHeaders(1, false)
		p.fr.WriteData(1, false, make([]byte, size))
		p.fr.WriteRSTStream(1, http2ErrCodeCancel)
		got := http2ConnWindowUpdates(p.sync())

		// The handler reads the body after the stream has been reset.
		close(readc)
		<-readDone
		got += http2ConnWindowUpdates(p.sync())

		// The handler exits; no second refund.
		close(exitc)
		time.Sleep(50 * time.Millisecond)
		got += http2ConnWindowUpdates(p.sync())
		if got != size {
			t.Errorf("connection-level WINDOW_UPDATEs total %v, want %v", got, size)
		}
	})

	t.Run("exit_without_reading", func(t *testing.T) {
		exitc := make(chan struct{})
		p := newHTTP2ServerTester(t, nil, HandlerFunc(func(w ResponseWriter, r *Request) {
			<-exitc
		}))
		p.writeRequestHeaders(1, false)
		p.fr.WriteData(1, false, make([]byte, size))
		p.fr.WriteRSTStream(1, http2ErrCodeCancel)
		got := http2ConnWindowUpdates(p.sync())

		// The handler exits without reading the body.
		// Flow control is returned, once.
		close(exitc)
		if got == 0 {
			got = int(p.wantFrame(http2FrameWindowUpdate, 0).increment)
		}
		time.Sleep(50 * time.Millisecond)
		got += http2ConnWindowUpdates(p.sync())
		if got != size {
			t.Errorf("connection-level WINDOW_UPDATEs total %v, want %v", got, size)
		}
	})

	t.Run("read_after_handler_exit", func(t *testing.T) {
		reqc := make(chan *Request, 1)
		p := newHTTP2ServerTester(t, nil, HandlerFunc(func(w ResponseWriter, r *Request) {
			<-r.Context().Done()
			reqc <- r
		}))
		p.writeRequestHeaders(1, false)
		p.fr.WriteData(1, false, make([]byte, size))
		p.sync()
		p.fr.WriteRSTStream(1, http2ErrCodeCancel)
		req := <-reqc
		got := int(p.wantFrame(http2FrameWindowUpdate, 0).increment)

		// Reading the body after the handler exits must not cause a
		// double refund.
		io.ReadAll(req.Body)
		time.Sleep(50 * time.Millisecond)
		got += http2ConnWindowUpdates(p.sync())
		if got != size {
			t.Errorf("connection-level WINDOW_UPDATEs total %v, want %v", got, size)
		}
	})

	t.Run("unstarted_handler", func(t *testing.T) {
		exitc := make(chan struct{})
		p := newHTTP2ServerTester(t, &http2Server{MaxConcurrentStreams: 1}, HandlerFunc(func(w ResponseWriter, r *Request) {
			<-exitc
		}))
		// Stream 1 uses the single handler slot.
		p.writeRequestHeaders(1, true)
		// Reset stream 1 so the client can open another stream without
		// exceeding the concurrent stream limit.
		p.fr.WriteRSTStream(1, http2ErrCodeCancel)
		// Stream 3 is queued in unstartedHandlers because the handler for
		// stream 1 is still executing.
		p.writeRequestHeaders(3, false)
		p.fr.WriteData(3, false, make([]byte, size))
		p.fr.WriteRSTStream(3, http2ErrCodeCancel)
		got := http2ConnWindowUpdates(p.sync())

		// Stream 1's handler exits. Stream 3 is removed from
		// unstartedHandlers and its flow control is returned.
		close(exitc)
		if got == 0 {
			got = int(p.wantFrame(http2FrameWindowUpdate, 0).increment)
		}
		time.Sleep(50 * time.Millisecond)
		got += http2ConnWindowUpdates(p.sync())
		if got != size {
			t.Errorf("connection-level WINDOW_UPDATEs total %v, want %v", got, size)
		}
	})
}

// TestServerHTTP2SettingsFlowControlUpdate checks that an increase of
// SETTINGS_INITIAL_WINDOW_SIZE which pushes a stream's window beyond the
// maximum is detected, at the latest when the server next writes to the
// stream.
func TestServerHTTP2SettingsFlowControlUpdate(t *testing.T) {
	const maxWindowSize = 1<<31 - 1 // RFC 9113, 6.9.1
	const windowIncrease = 1000
	for _, tt := range []struct {
		name       string
		initial    uint32
		wantGoAway bool
	}{
		{"within_limit", maxWindowSize - windowIncrease, false},
		{"beyond_limit", maxWindowSize - windowIncrease + 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writec := make(chan struct{})
			p := newHTTP2ServerTester(t, nil, HandlerFunc(func(w ResponseWriter, r *Request) {
				w.(Flusher).Flush()
				<-writec
				w.Write([]byte("hello"))
			}))
			p.writeRequestHeaders(1, true)
			p.wantFrame(http2FrameHeaders, 1)
			p.fr.WriteWindowUpdate(1, windowIncrease)
			p.fr.WriteSettings(http2Setting{ID: http2SettingInitialWindowSize, Val: tt.initial})

			// Make sure the server has processed the SETTINGS before the
			// handler writes. The server may report the error right away,
			// in which case it ignores the PING.
			p.fr.WritePing(false, [8]byte{'s', 'y', 'n', 'c'})
			var goAway *http2TestFrame
			for goAway == nil {
				f := p.readFrame()
				if f == nil {
					t.Fatal("connection closed")
				}
				if f.Type == http2FramePing && f.Flags.Has(http2FlagPingAck) {
					break
				}
				if f.Type == http2FrameGoAway {
					goAway = f
				}
			}
			close(writec)
			if tt.wantGoAway {
				if goAway == nil {
					goAway = p.wantFrame(http2FrameGoAway, 0)
				}
				if goAway.errCode != http2ErrCodeFlowControl {
					t.Errorf("GOAWAY code = %v, want %v", goAway.errCode, http2ErrCodeFlowControl)
				}
				return
			}
			if goAway != nil {
				t.Fatalf("unexpected GOAWAY, code %v", goAway.errCode)
			}
			if f := p.wantFrame(http2FrameData, 1); string(f.data) != "hello" {
				t.Errorf("DATA = %q, want %q", f.data, "hello")
			}
			for _, f := range p.sync() {
				if f.Type == http2FrameGoAway {
					t.Errorf("unexpected GOAWAY, code %v", f.errCode)
				}
			}
		})
	}
}

// TestTransportHTTP2SettingsFlowControlUpdate is the client counterpart of
// TestServerHTTP2SettingsFlowControlUpdate.
func TestTransportHTTP2SettingsFlowControlUpdate(t *testing.T) {
	const maxWindowSize = 1<<31 - 1 // RFC 9113, 6.9.1
	const windowIncrease = 1000
	for _, tt := range []struct {
		name       string
		initial    uint32
		wantGoAway bool
	}{
		{"within_limit", maxWindowSize - windowIncrease, false},
		{"beyond_limit", maxWindowSize - windowIncrease + 1, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, cc := newHTTP2ClientTester(t)
			pr, pw := io.Pipe()
			defer pw.Close()
			req, _ := NewRequest("POST", "https://dummy.tld/", pr)
			http2StartRoundTrip(cc, req)
			p.wantFrame(http2FrameHeaders, 1)
			p.fr.WriteWindowUpdate(1, windowIncrease)
			p.fr.WriteSettings(http2Setting{ID: http2SettingInitialWindowSize, Val: tt.initial})
			p.sync()

			go func() {
				pw.Write([]byte("a"))
				pw.Close()
			}()
			if tt.wantGoAway {
				if f := p.wantFrame(http2FrameGoAway, 0); f.errCode != http2ErrCodeFlowControl {
					t.Errorf("GOAWAY code = %v, want %v", f.errCode, http2ErrCodeFlowControl)
				}
				return
			}
			if f := p.wantFrame(http2FrameData, 1); string(f.data) != "a" {
				t.Errorf("DATA = %q, want %q", f.data, "a")
			}
			for _, f := range p.sync() {
				if f.Type == http2FrameGoAway {
					t.Errorf("unexpected GOAWAY, code %v", f.errCode)
				}
			}
		})
	}
}

// TestServerHTTP2HeaderTableSizeDuringWrite checks that a
// SETTINGS_HEADER_TABLE_SIZE change from the client is not applied to the
// server's HPACK encoder while a frame write, which may be using the encoder
// on another goroutine, is in progress. Without the fix, the race detector
// reports the concurrent use.
func TestServerHTTP2HeaderTableSizeDuringWrite(t *testing.T) {
	large := strings.Repeat("a", 2*http2bufWriterPoolBufferSize)
	p := newHTTP2ServerTester(t, nil, HandlerFunc(func(w ResponseWriter, r *Request) {
		// Large enough for the server to block writing the response
		// HEADERS to the connection while reads are paused.
		w.Header().Set("X-Large", large)
	}))

	// Leave the response HEADERS write for stream 1 in progress while the
	// client changes SETTINGS_HEADER_TABLE_SIZE twice.
	p.readMu.Lock()
	p.writeRequestHeaders(1, true)
	time.Sleep(50 * time.Millisecond)
	p.fr.WriteSettings(http2Setting{ID: http2SettingHeaderTableSize, Val: 0})
	p.fr.WriteSettings(http2Setting{ID: http2SettingHeaderTableSize, Val: 2048})
	time.Sleep(50 * time.Millisecond)
	p.readMu.Unlock()

	for _, streamID := range []uint32{1, 3} {
		if streamID != 1 {
			p.writeRequestHeaders(streamID, true)
		}
		f := p.wantFrame(http2FrameHeaders, streamID)
		got := make(map[string]string)
		for _, hf := range f.fields {
			got[hf.Name] = hf.Value
		}
		if got[":status"] != "200" || got["x-large"] != large {
			t.Errorf("stream %v: got response headers %v", streamID, f.fields)
		}
	}
}
