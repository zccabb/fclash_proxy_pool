package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Bind new ports to the primary listener's interface, including loopback-only setups.
func readRegions(path string, primary listenerConfig, optional []listenerConfig) ([]listenerConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var entries []struct {
		Port    int
		Pattern string
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), &entries); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	host, mainPort, err := net.SplitHostPort(primary.listen)
	if err != nil {
		return nil, err
	}
	reserved := map[string]bool{mainPort: true}
	for _, cfg := range optional {
		_, port, err := net.SplitHostPort(cfg.listen)
		if err != nil {
			return nil, err
		}
		reserved[port] = true
	}
	var result []listenerConfig
	seen := make(map[int]bool)
	for _, e := range entries {
		if e.Port < 1 || e.Port > 65535 || seen[e.Port] || strings.TrimSpace(e.Pattern) == "" {
			return nil, fmt.Errorf("%s: invalid or duplicate port or empty pattern for %d", path, e.Port)
		}
		seen[e.Port] = true
		pattern, err := regexp.Compile(e.Pattern)
		if err != nil {
			return nil, fmt.Errorf("%s port %d: %w", path, e.Port, err)
		}
		port := strconv.Itoa(e.Port)
		if reserved[port] {
			fmt.Fprintf(os.Stderr, "Skipping region on port %s: reserved by an existing listener\n", port)
			continue
		}
		result = append(result, listenerConfig{group: primary.group, upstream: primary.upstream,
			listen: net.JoinHostPort(host, port), preferFirst: true, pattern: pattern})
	}
	return result, nil
}
