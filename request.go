package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"
)

// requestSeries switches the shared Selector before each independent HTTP GET.
// Requests from this process are serial; external clients can still change the group.
func requestSeries(ctx context.Context, a *api, group, contains, proxyAddress, target string, count int, apply bool) error {
	targetURL, err := url.Parse(target)
	if err != nil || (targetURL.Scheme != "http" && targetURL.Scheme != "https") || targetURL.Host == "" || targetURL.User != nil {
		return errors.New("-request must be an absolute http(s) URL without credentials")
	}
	proxyURL, err := url.Parse(proxyAddress)
	if err != nil || proxyURL.Scheme != "http" || proxyURL.Host == "" {
		return errors.New("-proxy must be an HTTP proxy URL, e.g. http://127.0.0.1:7890")
	}
	if !apply {
		all, err := a.proxies(ctx)
		if err != nil {
			return err
		}
		names, err := candidates(all, group, contains)
		if err != nil {
			return err
		}
		if len(names) < 2 {
			return errors.New("at least two eligible nodes are required for a different node on each request")
		}
		current := all[group].Now
		for i := 1; i <= count; i++ {
			selected := next(names, current)
			fmt.Printf("[DRY RUN] request %d/%d: %s -> %s; GET %s via %s\n", i, count, current, selected, target, proxyAddress)
			current = selected
		}
		return nil
	}
	for i := 1; i <= count; i++ {
		all, err := a.proxies(ctx)
		if err != nil {
			return err
		}
		names, err := candidates(all, group, contains)
		if err != nil {
			return err
		}
		if len(names) < 2 {
			return errors.New("at least two eligible nodes are required for a different node on each request")
		}
		selected := next(names, all[group].Now)
		if err := a.selectProxy(ctx, group, selected); err != nil {
			return fmt.Errorf("request %d: select %q: %w", i, selected, err)
		}
		fmt.Fprintf(os.Stderr, "request %d/%d: selected %s\n", i, count, selected)
		if err := getThroughProxy(ctx, proxyURL, target); err != nil {
			return fmt.Errorf("request %d through %q: %w", i, selected, err)
		}
	}
	return nil
}

func getThroughProxy(ctx context.Context, proxyURL *url.URL, target string) error {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyURL(proxyURL)
	transport.DisableKeepAlives = true
	transport.ForceAttemptHTTP2 = false
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	fmt.Fprintf(os.Stderr, "HTTP %s\n", resp.Status)
	_, err = io.Copy(os.Stdout, resp.Body)
	if err == nil {
		fmt.Fprintln(os.Stdout)
	}
	return err
}
