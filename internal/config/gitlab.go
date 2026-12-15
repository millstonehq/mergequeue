package config

import (
	"errors"
	"net"
	"net/url"
)

// ValidateBaseURL checks the project API's instance root before it receives a token.
func ValidateBaseURL(baseURL string) error {
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("GitLab instance URL must have a host and no credentials, query or fragment")
	}
	local := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return errors.New("GitLab instance URL must use HTTPS except on loopback")
	}
	return nil
}
