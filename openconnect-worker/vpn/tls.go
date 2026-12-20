package vpn

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"openconnect-worker/base"
	"openconnect-worker/proto"
	"openconnect-worker/session"
)

// A TLS read can contain a partial CSTP frame or several frames.
func readCSTP(r io.Reader, pl *proto.Payload) error {
	var h [8]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return err
	}
	if !bytes.Equal(h[:4], proto.Header[:4]) || h[7] != 0 {
		return fmt.Errorf("invalid CSTP header")
	}
	n := int(binary.BigEndian.Uint16(h[4:6]))
	pl.Type = h[6]
	switch pl.Type {
	case 0, 3, 4, 5, 7, 9:
	default:
		return fmt.Errorf("unsupported CSTP type %#x", pl.Type)
	}
	if n > cap(pl.Data) || (n == 0 && pl.Type == 0) {
		return fmt.Errorf("invalid CSTP length %d", n)
	}
	pl.Data = pl.Data[:n]
	_, err := io.ReadFull(r, pl.Data)
	return err
}

func tlsChannel(conn net.Conn, bufR *bufio.Reader, c *session.ConnSession, resp *http.Response) {
	defer func() {
		c.Close()
		_ = conn.Close()
		_ = resp.Body.Close()
	}()
	go payloadOutTLSToServer(conn, c)
	for {
		pl := getPayloadBuffer()
		if err := readCSTP(bufR, pl); err != nil {
			putPayloadBuffer(pl)
			select {
			case <-c.CloseChan:
			default:
				base.Error("CSTP read:", err)
			}
			return
		}
		c.RecordReceived(pl.Type, len(pl.Data)+8)
		var out chan *proto.Payload
		switch pl.Type {
		case 0:
			out = c.PayloadIn
		case 3:
			pl.Type = 4 // echo the complete DPD request body
			out = c.PayloadOutTLS
		case 5, 9:
			putPayloadBuffer(pl)
			c.ServerClosed.Store(true)
			base.Info("Session terminated by server")
			return
		default:
			putPayloadBuffer(pl)
			continue
		}
		select {
		case out <- pl:
		case <-c.CloseChan:
			putPayloadBuffer(pl)
			return
		}
	}
}

func payloadOutTLSToServer(conn net.Conn, c *session.ConnSession) {
	defer c.Close()
	for {
		var pl *proto.Payload
		select {
		case pl = <-c.PayloadOutTLS:
		case <-c.CloseChan:
			return
		}
		n := len(pl.Data)
		frame := pl.Data
		if cap(frame) < n+8 {
			frame = make([]byte, n+8)
		} else {
			frame = frame[:n+8]
		}
		copy(frame[8:], pl.Data)
		copy(frame, proto.Header)
		binary.BigEndian.PutUint16(frame[4:6], uint16(n))
		frame[6] = pl.Type
		started := c.BeginWrite()
		writeTimeout := 20 * time.Second
		if c.Reconnecting != nil {
			writeTimeout = 75 * time.Second
		} // bounded WS grace and watchdog own tunnel recovery
		_ = conn.SetWriteDeadline(started.Add(writeTimeout))
		written, err := conn.Write(frame)
		if err == nil && written != len(frame) {
			err = io.ErrShortWrite
		}
		if err == nil {
			c.RecordSent(pl.Type, written, started)
		}
		putPayloadBuffer(pl)
		if err != nil {
			base.Error("CSTP write:", err)
			return
		}
	}
}
