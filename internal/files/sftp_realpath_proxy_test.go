package files

// Realpath-intercepting fixture proxy. pkg/sftp's own server answers
// SSH_FXP_REALPATH lexically — filepath.Abs plus cleaning, never symlink
// resolution — because it is a transport fixture, not a posix truth
// oracle. Real deployments front OpenSSH-class servers whose realpath
// genuinely canonicalizes, and the resolution-aware dedupe key depends
// on that truth. The proxy below sits in the fixture pipe, forwards
// every frame verbatim in both directions EXCEPT realpath requests,
// which it answers itself with host-genuine symlink resolution over the
// fixture root. Everything else about the fixture is unchanged: real
// wire, real server, real operations.

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"sync"
)

const (
	fxpRealpath = 16
	fxpName     = 104
	fxpStatus   = 101
)

// realpathProxy pipes clientConn<->serverConn, answering realpath
// requests with host resolution. Resolution semantic mirrors the
// provider's own evalDeepest rules: resolve what exists, rejoin the
// nonexistent tail lexically — which is also what OpenSSH's realpath
// does not do (it fails ENOENT), but the provider's walk handles the
// stripping itself; the proxy only needs to canonicalize what EXISTS
// and fail what does not, exactly like a genuine server.
func realpathProxy(clientSide, serverSide net.Conn) {
	defer clientSide.Close()
	defer serverSide.Close()
	var wg sync.WaitGroup
	wg.Add(2)
	// server→client: verbatim
	go func() {
		defer wg.Done()
		io.Copy(clientSide, serverSide)
	}()
	// client→server: intercept realpath frames
	go func() {
		defer wg.Done()
		for {
			frame, err := readFrame(serverSide, clientSide)
			if err != nil {
				return
			}
			if frame == nil {
				continue // intercepted and answered
			}
		}
	}()
	wg.Wait()
}

// readFrame reads one frame from the client side. Ordinary frames are
// forwarded to the server and returned as handled; realpath frames are
// answered directly to the client and swallowed (nil return).
func readFrame(serverSide, clientSide net.Conn) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(clientSide, lenBuf[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n > 1<<20 || n < 1 {
		return nil, fmt.Errorf("frame length %d out of fixture bounds", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(clientSide, payload); err != nil {
		return nil, err
	}
	if payload[0] != fxpRealpath {
		// verbatim forward, frame reassembled
		if _, err := serverSide.Write(lenBuf[:]); err != nil {
			return nil, err
		}
		if _, err := serverSide.Write(payload); err != nil {
			return nil, err
		}
		return payload, nil
	}
	// decode: type(1) id(4) pathlen(4) path
	if len(payload) < 9 {
		return nil, fmt.Errorf("short realpath frame")
	}
	id := binary.BigEndian.Uint32(payload[1:5])
	plen := binary.BigEndian.Uint32(payload[5:9])
	if int(plen) > len(payload)-9 {
		return nil, fmt.Errorf("realpath path overruns frame")
	}
	reqPath := string(payload[9 : 9+plen])
	answerRealpath(clientSide, id, reqPath)
	return nil, nil
}

func answerRealpath(clientSide net.Conn, id uint32, reqPath string) {
	resolved, err := filepath.EvalSymlinks(reqPath)
	var frame []byte
	if err != nil {
		// SSH_FXP_STATUS: id, code(2=SSH_FX_NO_SUCH_FILE), msg, lang
		msg := "no such file"
		body := make([]byte, 0, 64)
		body = appendU32(body, id)
		body = appendU32(body, 2)
		body = appendU32(body, uint32(len(msg)))
		body = append(body, msg...)
		body = appendU32(body, 0)
		frame = frameWithType(fxpStatus, body)
	} else {
		// SSH_FXP_NAME: id, count(1), one name triple with empty attrs
		abs, _ := filepath.Abs(resolved)
		abs = filepath.ToSlash(abs)
		body := make([]byte, 0, len(abs)*2+32)
		body = appendU32(body, id)
		body = appendU32(body, 1)
		body = appendU32(body, uint32(len(abs)))
		body = append(body, abs...)
		body = appendU32(body, uint32(len(abs)))
		body = append(body, abs...)
		body = appendU32(body, 0) // attr flags: none present
		frame = frameWithType(fxpName, body)
	}
	clientSide.Write(frame)
}

func appendU32(b []byte, v uint32) []byte {
	var tmp [4]byte
	binary.BigEndian.PutUint32(tmp[:], v)
	return append(b, tmp[:]...)
}

func frameWithType(typ byte, body []byte) []byte {
	frame := make([]byte, 0, len(body)+5)
	frame = appendU32(frame, uint32(len(body)+1))
	frame = append(frame, typ)
	frame = append(frame, body...)
	return frame
}

