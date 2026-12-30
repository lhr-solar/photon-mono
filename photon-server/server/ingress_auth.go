package main

import (
	"bufio"
	"crypto/subtle"
	"errors"
	"io"
	"net"
	"strings"
	"time"
)

const (
	// ingressAuthPrefix is the one-line handshake sent by the car before CANP
	// batches when PHOTON_INGRESS_TOKEN is configured: "PHOTON_CAR <token>\n".
	ingressAuthPrefix  = "PHOTON_CAR "
	ingressAuthTimeout = 5 * time.Second
	ingressAuthMaxLine = 256
)

var errIngressAuthFailed = errors.New("ingress authentication failed")

// authenticateIngress checks the car's auth prelude when token is non-empty,
// returning a reader positioned at the first byte of the CANP stream.
// When token is empty, conn is returned unchanged for backwards compatibility.
func authenticateIngress(conn net.Conn, token string) (io.Reader, error) {
	if token == "" {
		return conn, nil
	}
	_ = conn.SetReadDeadline(time.Now().Add(ingressAuthTimeout))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()

	br := bufio.NewReaderSize(conn, 4096)
	line, err := readBoundedLine(br, ingressAuthMaxLine)
	if err != nil {
		return nil, errIngressAuthFailed
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, ingressAuthPrefix) {
		return nil, errIngressAuthFailed
	}
	got := line[len(ingressAuthPrefix):]
	if len(got) != len(token) || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
		return nil, errIngressAuthFailed
	}
	return br, nil
}

// readBoundedLine reads up to maxBytes until '\n', returning an error if the
// line exceeds maxBytes or EOF is reached before '\n'.
func readBoundedLine(br *bufio.Reader, maxBytes int) (string, error) {
	var buf []byte
	for len(buf) < maxBytes {
		b, err := br.ReadByte()
		if err != nil {
			return "", err
		}
		buf = append(buf, b)
		if b == '\n' {
			return string(buf), nil
		}
	}
	return "", errors.New("auth line too long")
}
