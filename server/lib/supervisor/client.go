// Package supervisor talks to supervisord's XML-RPC interface over its local
// Unix socket, which avoids starting a supervisorctl process per call.
package supervisor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// Fault codes from supervisord's xmlrpc module.
const (
	FaultBadName        = 10
	FaultSpawnError     = 50
	FaultAlreadyStarted = 60
	FaultNotRunning     = 70
)

// ErrUnavailable wraps failures to connect to the socket. When it is returned,
// no request reached supervisord, so the caller may safely retry another way.
var ErrUnavailable = errors.New("supervisord socket unavailable")

// Fault is an XML-RPC fault returned by supervisord.
type Fault struct {
	Code    int
	Message string
}

func (f *Fault) Error() string {
	return fmt.Sprintf("supervisord fault %d: %s", f.Code, f.Message)
}

// IsFault reports whether err is a supervisord fault with the given code.
func IsFault(err error, code int) bool {
	var f *Fault
	return errors.As(err, &f) && f.Code == code
}

const maxResponseBytes = 1 << 20

// Client calls supervisord on a Unix socket.
type Client struct {
	SocketPath string
}

// SocketFromConfig returns the Unix socket supervisorctl uses according to the
// [supervisorctl] section of a supervisord config file. It returns false when
// the server URL is not a Unix socket or the section sets credentials, since
// this client does not send them.
func SocketFromConfig(path string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	var section, socket string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == ';' || line[0] == '#' {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		if section != "supervisorctl" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "serverurl":
			value = strings.TrimSpace(value)
			if !strings.HasPrefix(value, "unix://") {
				return "", false
			}
			socket = strings.TrimPrefix(value, "unix://")
		case "username", "password":
			return "", false
		}
	}
	return socket, socket != ""
}

// ProcessState returns the supervisord state name of a program, such as
// RUNNING or STOPPED.
func (c *Client) ProcessState(ctx context.Context, name string) (string, error) {
	v, err := c.call(ctx, "supervisor.getProcessInfo", name)
	if err != nil {
		return "", err
	}
	for _, m := range v.Members {
		if m.Name == "statename" {
			return m.Value.text(), nil
		}
	}
	return "", errors.New("supervisord process info has no statename")
}

// StartProcess starts a program and waits until supervisord considers it
// started (RUNNING after startsecs) or reports a spawn failure.
func (c *Client) StartProcess(ctx context.Context, name string) error {
	return c.boolCall(ctx, "supervisor.startProcess", name)
}

// StopProcess stops a program and waits until it has exited.
func (c *Client) StopProcess(ctx context.Context, name string) error {
	return c.boolCall(ctx, "supervisor.stopProcess", name)
}

func (c *Client) boolCall(ctx context.Context, method, name string) error {
	v, err := c.call(ctx, method, name)
	if err != nil {
		return err
	}
	if v.Boolean == nil || strings.TrimSpace(*v.Boolean) != "1" {
		return fmt.Errorf("%s(%s) returned false", method, name)
	}
	return nil
}

// call sends one request on a fresh connection, with wait=true for start and
// stop. It returns ErrUnavailable only when the connection cannot be made.
func (c *Client) call(ctx context.Context, method, name string) (*value, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	body := requestBody(method, name, method != "supervisor.getProcessInfo")
	req, err := http.NewRequest(http.MethodPost, "http://localhost/RPC2", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml")
	req.Close = true

	res, err := func() (*http.Response, error) {
		if err := req.Write(conn); err != nil {
			return nil, err
		}
		return http.ReadResponse(bufio.NewReader(conn), req)
	}()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("%s(%s): %w", method, name, ctxErr)
		}
		return nil, fmt.Errorf("%s(%s): %w", method, name, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s(%s): HTTP %s", method, name, res.Status)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("%s(%s): %w", method, name, err)
	}
	return parseResponse(data)
}

func requestBody(method, name string, wait bool) []byte {
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0"?><methodCall><methodName>`)
	xml.EscapeText(&b, []byte(method))
	b.WriteString(`</methodName><params><param><value><string>`)
	xml.EscapeText(&b, []byte(name))
	b.WriteString(`</string></value></param>`)
	if wait {
		b.WriteString(`<param><value><boolean>1</boolean></value></param>`)
	}
	b.WriteString(`</params></methodCall>`)
	return b.Bytes()
}

type value struct {
	String  *string  `xml:"string"`
	Int     *string  `xml:"int"`
	I4      *string  `xml:"i4"`
	Boolean *string  `xml:"boolean"`
	Members []member `xml:"struct>member"`
	Chars   string   `xml:",chardata"`
}

type member struct {
	Name  string `xml:"name"`
	Value value  `xml:"value"`
}

func (v value) text() string {
	if v.String != nil {
		return *v.String
	}
	return strings.TrimSpace(v.Chars)
}

func (v value) int() (int, bool) {
	s := v.Int
	if s == nil {
		s = v.I4
	}
	if s == nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(*s))
	return n, err == nil
}

func parseResponse(data []byte) (*value, error) {
	var res struct {
		Params []value `xml:"params>param>value"`
		Fault  *value  `xml:"fault>value"`
	}
	if err := xml.Unmarshal(data, &res); err != nil {
		return nil, fmt.Errorf("decode supervisord response: %w", err)
	}
	if res.Fault != nil {
		f := &Fault{Code: -1}
		for _, m := range res.Fault.Members {
			switch m.Name {
			case "faultCode":
				if n, ok := m.Value.int(); ok {
					f.Code = n
				}
			case "faultString":
				f.Message = m.Value.text()
			}
		}
		return nil, f
	}
	if len(res.Params) != 1 {
		return nil, fmt.Errorf("supervisord response has %d values, want 1", len(res.Params))
	}
	return &res.Params[0], nil
}
