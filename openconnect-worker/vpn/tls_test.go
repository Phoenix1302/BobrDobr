package vpn

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/iotest"
	"time"

	"openconnect-worker/base"
	"openconnect-worker/proto"
	"openconnect-worker/session"
)

func TestReadCSTPBoundaries(t *testing.T) {
	stream := []byte("STF\x01\x00\x03\x00\x00abcSTF\x01\x00\x00\x04\x00")
	for _, r := range []io.Reader{bytes.NewReader(stream), iotest.OneByteReader(bytes.NewReader(stream))} {
		pl := getPayloadBuffer()
		if err := readCSTP(r, pl); err != nil || string(pl.Data) != "abc" || pl.Type != 0 {
			t.Fatalf("first frame: %v", err)
		}
		if err := readCSTP(r, pl); err != nil || len(pl.Data) != 0 || pl.Type != 4 {
			t.Fatalf("second frame: %v", err)
		}
		putPayloadBuffer(pl)
	}
	for _, raw := range []string{"STF", "BAD\x01\x00\x00\x04\x00", "STF\x01\xff\xff\x00\x00", "STF\x01\x00\x02\x00\x00a", "STF\x01\x00\x00\x0a\x00"} {
		pl := getPayloadBuffer()
		if readCSTP(bytes.NewBufferString(raw), pl) == nil {
			t.Errorf("accepted invalid frame %q", raw)
		}
		putPayloadBuffer(pl)
	}
}

func TestDPDEchoAndServerTermination(t *testing.T) {
	base.InitLog()
	local, remote := net.Pipe()
	defer remote.Close()
	remote.SetDeadline(time.Now().Add(2 * time.Second))
	c := new(session.Session).NewConnSession(&http.Header{})
	go tlsChannel(local, bufio.NewReader(local), c, &http.Response{Body: http.NoBody})
	if _, err := remote.Write([]byte("STF\x01\x00\x02\x03\x00hi")); err != nil {
		t.Fatal(err)
	}
	pl := &proto.Payload{Data: make([]byte, 64)}
	if err := readCSTP(remote, pl); err != nil || pl.Type != 4 || string(pl.Data) != "hi" {
		t.Fatalf("echo: %v %v", pl, err)
	}
	if _, err := remote.Write([]byte("STF\x01\x00\x00\x05\x00")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.CloseChan:
		if !c.ServerClosed.Load() {
			t.Fatal("server disconnect should not retry")
		}
	case <-time.After(time.Second):
		t.Fatal("did not close")
	}
}
