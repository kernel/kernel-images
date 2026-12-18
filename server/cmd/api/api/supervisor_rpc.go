package api

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const (
	supervisorFaultAlreadyStarted = 60
	supervisorFaultNotRunning     = 70
)

var errChromiumAlreadyStopped = errors.New("chromium already stopped")

// supervisorSocketPath is the Unix domain socket supervisord serves XML-RPC on.
// It is a variable so tests can point it at a temporary socket.
var supervisorSocketPath = "/var/run/supervisor.sock"

type supervisorFaultError struct {
	Code    int
	Message string
}

func (e *supervisorFaultError) Error() string {
	return fmt.Sprintf("supervisord xmlrpc fault %d: %s", e.Code, e.Message)
}

type xmlrpcMethodResponse struct {
	Params *struct {
		Param []struct {
			Value xmlrpcValue `xml:"value"`
		} `xml:"param"`
	} `xml:"params"`
	Fault *struct {
		Value xmlrpcValue `xml:"value"`
	} `xml:"fault"`
}

type xmlrpcValue struct {
	String  *string       `xml:"string"`
	Int     *int          `xml:"int"`
	I4      *int          `xml:"i4"`
	Boolean *string       `xml:"boolean"`
	Struct  *xmlrpcStruct `xml:"struct"`
	Raw     string        `xml:",chardata"`
}

type xmlrpcStruct struct {
	Members []xmlrpcMember `xml:"member"`
}

type xmlrpcMember struct {
	Name  string      `xml:"name"`
	Value xmlrpcValue `xml:"value"`
}

func (v xmlrpcValue) stringVal() string {
	if v.String != nil {
		return *v.String
	}
	return strings.TrimSpace(v.Raw)
}

func (v xmlrpcValue) intVal() (int, bool) {
	if v.Int != nil {
		return *v.Int, true
	}
	if v.I4 != nil {
		return *v.I4, true
	}
	n, err := strconv.Atoi(strings.TrimSpace(v.Raw))
	if err != nil {
		return 0, false
	}
	return n, true
}

func (v xmlrpcValue) boolVal() bool {
	raw := strings.TrimSpace(v.Raw)
	if v.Boolean != nil {
		raw = strings.TrimSpace(*v.Boolean)
	}
	return raw == "1" || strings.EqualFold(raw, "true")
}

func supervisorSocketAvailable() bool {
	if supervisorSocketPath == "" {
		return false
	}
	info, err := os.Stat(supervisorSocketPath)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

func supervisorRPC(ctx context.Context, sockPath, method string, paramsXML string) (*xmlrpcMethodResponse, error) {
	var body bytes.Buffer
	body.WriteString(`<?xml version="1.0"?><methodCall><methodName>`)
	_ = xml.EscapeText(&body, []byte(method))
	body.WriteString(`</methodName><params>`)
	body.WriteString(paramsXML)
	body.WriteString(`</params></methodCall>`)

	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(dialCtx, "unix", sockPath)
		},
	}
	defer transport.CloseIdleConnections()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost/RPC2", &body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "text/xml")

	client := &http.Client{Transport: transport}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("supervisord xmlrpc %s: HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var parsed xmlrpcMethodResponse
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("supervisord xmlrpc %s: decode response: %w", method, err)
	}
	if parsed.Fault != nil {
		fault := &supervisorFaultError{}
		if parsed.Fault.Value.Struct != nil {
			for _, m := range parsed.Fault.Value.Struct.Members {
				switch m.Name {
				case "faultCode":
					if code, ok := m.Value.intVal(); ok {
						fault.Code = code
					}
				case "faultString":
					fault.Message = m.Value.stringVal()
				}
			}
		}
		return nil, fault
	}
	return &parsed, nil
}

func xmlrpcStringParam(s string) string {
	var buf bytes.Buffer
	buf.WriteString("<param><value><string>")
	_ = xml.EscapeText(&buf, []byte(s))
	buf.WriteString("</string></value></param>")
	return buf.String()
}

func xmlrpcBoolParam(b bool) string {
	if b {
		return "<param><value><boolean>1</boolean></value></param>"
	}
	return "<param><value><boolean>0</boolean></value></param>"
}

func supervisorRPCStopProcess(ctx context.Context, sockPath, name string) ([]byte, bool, error) {
	params := xmlrpcStringParam(name) + xmlrpcBoolParam(true)
	resp, err := supervisorRPC(ctx, sockPath, "supervisor.stopProcess", params)
	if err != nil {
		var fault *supervisorFaultError
		if errors.As(err, &fault) && fault.Code == supervisorFaultNotRunning {
			// Supervisord raises NOT_RUNNING whenever the process is outside
			// RUNNING_STATES — including STOPPING, where the process may still
			// be alive. Query process info to distinguish already-stopped from
			// still-stopping.
			status, statusLine, statusErr := supervisorRPCProcessInfo(ctx, sockPath, name)
			if statusErr == nil {
				switch status {
				case "STOPPED", "EXITED", "FATAL":
					return []byte(statusLine), true, errChromiumAlreadyStopped
				case "STOPPING":
					return []byte(statusLine), false, errChromiumAlreadyStopped
				}
			}
			return []byte(fault.Message), false, err
		}
		return []byte(err.Error()), false, err
	}
	if resp.Params == nil || len(resp.Params.Param) == 0 || !resp.Params.Param[0].Value.boolVal() {
		return nil, false, fmt.Errorf("supervisor.stopProcess(%s) returned false", name)
	}
	return []byte(name + ": stopped"), true, nil
}

func supervisorRPCStartProcess(ctx context.Context, sockPath, name string) ([]byte, error) {
	params := xmlrpcStringParam(name) + xmlrpcBoolParam(false)
	resp, err := supervisorRPC(ctx, sockPath, "supervisor.startProcess", params)
	if err != nil {
		var fault *supervisorFaultError
		if errors.As(err, &fault) && fault.Code == supervisorFaultAlreadyStarted {
			return []byte(fault.Message), nil
		}
		return []byte(err.Error()), err
	}
	if resp.Params == nil || len(resp.Params.Param) == 0 || !resp.Params.Param[0].Value.boolVal() {
		return nil, fmt.Errorf("supervisor.startProcess(%s) returned false", name)
	}
	return []byte(name + ": started"), nil
}

func supervisorRPCProcessInfo(ctx context.Context, sockPath, name string) (string, string, error) {
	resp, err := supervisorRPC(ctx, sockPath, "supervisor.getProcessInfo", xmlrpcStringParam(name))
	if err != nil {
		return "", err.Error(), err
	}
	if resp.Params == nil || len(resp.Params.Param) == 0 || resp.Params.Param[0].Value.Struct == nil {
		return "", "", fmt.Errorf("supervisor.getProcessInfo(%s): missing struct response", name)
	}
	var statename, description string
	for _, m := range resp.Params.Param[0].Value.Struct.Members {
		switch m.Name {
		case "statename":
			statename = strings.TrimSpace(m.Value.stringVal())
		case "description":
			description = strings.TrimSpace(m.Value.stringVal())
		}
	}
	if statename == "" {
		return "", "", fmt.Errorf("supervisor.getProcessInfo(%s): missing statename", name)
	}
	line := name + " " + statename
	if description != "" {
		line += " " + description
	}
	return statename, line, nil
}

// chromiumServiceStop stops the chromium supervisord program. When confirmed is
// true, supervisord already confirmed the process reached STOPPED synchronously.
func chromiumServiceStop(ctx context.Context) ([]byte, bool, error) {
	if supervisorSocketAvailable() {
		return supervisorRPCStopProcess(ctx, supervisorSocketPath, "chromium")
	}
	out, err := exec.CommandContext(ctx, "supervisorctl", supervisorctlArgv("stop", "chromium")...).CombinedOutput()
	return out, false, err
}

// chromiumServiceStart starts the chromium supervisord program.
func chromiumServiceStart(ctx context.Context) ([]byte, error) {
	if supervisorSocketAvailable() {
		return supervisorRPCStartProcess(ctx, supervisorSocketPath, "chromium")
	}
	return exec.CommandContext(ctx, "supervisorctl", supervisorctlArgv("start", "chromium")...).CombinedOutput()
}

// chromiumServiceStatus returns supervisord's state word for chromium (RUNNING,
// STOPPED, ...) and its status line.
func chromiumServiceStatus(ctx context.Context) (string, string, error) {
	if supervisorSocketAvailable() {
		return supervisorRPCProcessInfo(ctx, supervisorSocketPath, "chromium")
	}
	out, err := exec.CommandContext(ctx, "supervisorctl", supervisorctlArgv("status", "chromium")...).CombinedOutput()
	text := strings.TrimSpace(string(out))
	if fields := strings.Fields(text); len(fields) >= 2 {
		return fields[1], text, nil
	}
	if err != nil {
		return "", text, err
	}
	return "", text, fmt.Errorf("unexpected supervisorctl status output: %q", text)
}
