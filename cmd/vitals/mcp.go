package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// mcpBridge connects an MCP client that only speaks stdio (e.g. Claude
// Desktop) to a Vitals agent's /mcp endpoint.
func mcpBridge(args []string) {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	target := fs.String("url", "http://127.0.0.1:19990/mcp", "the agent's MCP endpoint")
	tokenFile := fs.String("token-file", "", "file holding the API token (default: $VITALS_TOKEN)")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: vitals mcp [-url URL] [-token-file FILE]\n\nBridges MCP over stdio to a Vitals agent. The API token is read from -token-file or the VITALS_TOKEN environment variable.\n\n")
		fs.PrintDefaults()
	}
	fs.Parse(args)
	token := os.Getenv("VITALS_TOKEN")
	if *tokenFile != "" {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "vitals mcp: %v\n", err)
			os.Exit(1)
		}
		token = strings.TrimSpace(string(b))
	}
	hc := &http.Client{Timeout: 5 * time.Minute}
	var (
		outMu   sync.Mutex
		verMu   sync.Mutex
		version string
		wg      sync.WaitGroup
	)
	out := bufio.NewWriter(os.Stdout)
	write := func(b []byte) {
		b = bytes.TrimSpace(b)
		if len(b) == 0 {
			return
		}
		outMu.Lock()
		out.Write(b)
		out.WriteByte('\n')
		out.Flush()
		outMu.Unlock()
	}
	rpcError := func(id json.RawMessage, msg string) {
		if len(id) == 0 {
			return
		}
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32603, "message": msg}})
		write(b)
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64*1024), 16<<20)
	for in.Scan() {
		line := append([]byte(nil), bytes.TrimSpace(in.Bytes())...)
		if len(line) == 0 {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(line, &msg)
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest("POST", *target, bytes.NewReader(line))
			if err != nil {
				rpcError(msg.ID, err.Error())
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			verMu.Lock()
			if version != "" {
				req.Header.Set("MCP-Protocol-Version", version)
			}
			verMu.Unlock()
			resp, err := hc.Do(req)
			if err != nil {
				rpcError(msg.ID, "cannot reach the Vitals agent: "+err.Error())
				return
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			switch {
			case resp.StatusCode == http.StatusAccepted:
			case resp.StatusCode != http.StatusOK:
				rpcError(msg.ID, fmt.Sprintf("the Vitals agent answered %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
			case strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream"):
				for _, l := range strings.Split(string(body), "\n") {
					if d, ok := strings.CutPrefix(l, "data:"); ok {
						write([]byte(d))
					}
				}
			default:
				if msg.Method == "initialize" {
					var r struct {
						Result struct {
							ProtocolVersion string `json:"protocolVersion"`
						} `json:"result"`
					}
					if json.Unmarshal(body, &r) == nil {
						verMu.Lock()
						version = r.Result.ProtocolVersion
						verMu.Unlock()
					}
				}
				write(body)
			}
		}()
		if msg.Method == "initialize" {
			wg.Wait() // later requests carry the negotiated version
		}
	}
	wg.Wait()
}
