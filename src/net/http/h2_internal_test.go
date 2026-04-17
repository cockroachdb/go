// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build !nethttpomithttp2

package http

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"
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
