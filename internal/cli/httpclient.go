package cli

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"time"
)

func httpGetJSON(port int, path string, timeout time.Duration) (map[string]any, error) {
	// Loopback management calls must never be routed through HTTP_PROXY;
	// http.DefaultTransport would use ProxyFromEnvironment.
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: timeout}
	response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func httpPostJSON(port int, path string, connectTimeout, totalTimeout time.Duration) (map[string]any, error) {
	transport := &http.Transport{DialContext: (&net.Dialer{Timeout: connectTimeout}).DialContext}
	client := &http.Client{Transport: transport, Timeout: totalTimeout}
	response, err := client.Post(fmt.Sprintf("http://127.0.0.1:%d%s", port, path), "application/json", nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var payload map[string]any
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		return nil, err
	}
	if response.StatusCode >= 400 {
		return payload, fmt.Errorf("HTTP status %d", response.StatusCode)
	}
	return payload, nil
}
