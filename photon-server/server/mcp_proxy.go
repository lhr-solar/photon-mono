package main

import (
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
)

const (
	defaultMcpURL        = "http://127.0.0.1:9100"
	maxMcpBytes          = 1 << 20
	mcpConsoleCookieName = "photon_ui"
)

var mcpPaths = []string{"/mcp", "/authorize", "/token", "/register", "/consent", "/auth/callback", "/.well-known/"}

func resolveMcpURL() string {
	if env := strings.TrimSpace(os.Getenv("PHOTON_MCP_URL")); env != "" {
		return env
	}
	return defaultMcpURL
}

func mcpProxy(base string) http.Handler {
	target, err := url.Parse(base)
	if err != nil || target.Host == "" || (target.Scheme != "http" && target.Scheme != "https") {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "PHOTON_MCP_URL is not a URL", http.StatusBadGateway)
		})
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		director(r)
		r.Host = target.Host
		cookies := r.Cookies()
		r.Header.Del("Cookie")
		for _, c := range cookies {
			if c.Name != mcpConsoleCookieName {
				r.AddCookie(c)
			}
		}
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if r.Context().Err() != nil {
			return
		}
		if ue, ok := err.(*url.Error); ok {
			err = ue.Err
		}
		log.Printf("[photon-server] mcp proxy %s: %v", r.URL.Path, err)
		http.Error(w, "MCP server unreachable", http.StatusBadGateway)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxMcpBytes)
		proxy.ServeHTTP(w, r)
	})
}
