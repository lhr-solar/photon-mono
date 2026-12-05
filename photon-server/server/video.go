package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

var videoRuntime struct {
	ingressListening atomic.Bool
	bytesIn          atomic.Uint64
	packetsIn        atomic.Uint64
	lastReceiveMS    atomic.Int64
	acceptFailures   atomic.Uint64
}

func listenVideoIngress(
	ctx context.Context,
	conn net.PacketConn,
	store *VideoStore,
	clock *RTPClock,
) {
	videoRuntime.ingressListening.Store(true)
	defer videoRuntime.ingressListening.Store(false)

	buf := make([]byte, 65535)
	depay := &RTPDepacketizer{}
	for {
		_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				continue
			}
			select {
			case <-ctx.Done():
				return
			default:
				continue
			}
		}
		if n == 0 {
			continue
		}
		ingestRTPDatagram(ctx, store, clock, depay, buf[:n])
	}
}

// listenVideoIngressTCP accepts the Oracle-pipe path: a plain TCP client sends
// length-prefixed RTP datagrams (u32be length + packet). Same payload as UDP
// :6200, so SSH -R 6200 can carry video the way it already carries CANP :6100.
// Senders do not SSH; they connect to the public IP.
func listenVideoIngressTCP(
	ctx context.Context,
	listener net.Listener,
	store *VideoStore,
	clock *RTPClock,
	connWg *sync.WaitGroup,
) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return
			default:
				videoRuntime.acceptFailures.Add(1)
				continue
			}
		}
		connWg.Add(1)
		go func(c net.Conn) {
			defer connWg.Done()
			serveVideoIngressTCP(ctx, c, store, clock)
		}(conn)
	}
}

func serveVideoIngressTCP(ctx context.Context, conn net.Conn, store *VideoStore, clock *RTPClock) {
	defer conn.Close()
	depay := &RTPDepacketizer{}
	hdr := make([]byte, 4)
	for {
		if ctx.Err() != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(conn, hdr); err != nil {
			if ctx.Err() != nil {
				return
			}
			if isTimeout(err) {
				continue
			}
			return
		}
		n := binary.BigEndian.Uint32(hdr)
		if n == 0 || n > 65535 {
			return
		}
		pkt := make([]byte, n)
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := io.ReadFull(conn, pkt); err != nil {
			return
		}
		ingestRTPDatagram(ctx, store, clock, depay, pkt)
	}
}

func ingestRTPDatagram(
	ctx context.Context,
	store *VideoStore,
	clock *RTPClock,
	depay *RTPDepacketizer,
	datagram []byte,
) {
	videoRuntime.bytesIn.Add(uint64(len(datagram)))
	videoRuntime.packetsIn.Add(1)
	nowMS := videoNowMS()
	videoRuntime.lastReceiveMS.Store(int64(nowMS))

	nals := depay.Push(datagram)
	for _, nal := range nals {
		// The RTP timestamp is the sender's clock; RTCP sender reports are
		// what make it comparable to telemetry time. Receive time survives
		// as a labelled fallback rather than as the silent default it used
		// to be (§8.5).
		wallMS, prov := nowMS, clockProvReceive
		if clock != nil {
			wallMS, prov = clock.WallMs(nal.RTPTimestamp, nowMS)
		}
		if _, err := store.AppendStamped(nal.Payload, wallMS, nal.RTPTimestamp, nowMS, prov); err != nil {
			if ctx.Err() != nil {
				return
			}
		}
	}
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func openVideoIngress(addr string) (net.PacketConn, error) {
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, err
	}
	if err := conn.SetReadBuffer(4 * 1024 * 1024); err != nil {
		log.Printf("[photon-server] video ingress: could not raise UDP read buffer: %v", err)
	}
	return conn, nil
}
