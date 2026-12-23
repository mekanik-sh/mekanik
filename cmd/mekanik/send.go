package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// tokenEnv holds the Fleet token. It is not a flag, because flags show up in
// the process list.
const tokenEnv = "MEKANIK_FLEET_TOKEN"

func checkFleetURL(address, token string, insecure bool) error {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("--fleet %q is not an http or https address", address)
	}
	if token == "" {
		return errors.New("set " + tokenEnv + " to the Fleet server's token")
	}
	ip := net.ParseIP(u.Hostname())
	local := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme == "http" && !local && !insecure {
		return errors.New("--fleet uses plain http, which would show the token to the network: use https or --insecure-http")
	}
	return nil
}

func send(ctx context.Context, address, token string, body []byte) error {
	target := strings.TrimRight(address, "/") + "/api/v1/reports"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	// A redirect could turn the POST into a GET that looks like success.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("fleet server answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}
