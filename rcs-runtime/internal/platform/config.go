package platform

import (
	"errors"
	"net"
	"strconv"
	"strings"
)

type config struct {
	siteID   string
	httpAddr string
}

func loadConfig(getenv func(string) string) (config, error) {
	cfg := config{
		siteID:   strings.TrimSpace(getenv("RCS_SITE_ID")),
		httpAddr: strings.TrimSpace(getenv("RCS_HTTP_ADDR")),
	}
	var problems []error
	if cfg.siteID == "" {
		problems = append(problems, errors.New("RCS_SITE_ID is required"))
	}
	if cfg.httpAddr == "" {
		problems = append(problems, errors.New("RCS_HTTP_ADDR is required"))
	} else if !validListenAddress(cfg.httpAddr) {
		problems = append(problems, errors.New("RCS_HTTP_ADDR must be a host:port with a numeric port from 0 to 65535"))
	}
	return cfg, errors.Join(problems...)
}

func validListenAddress(addr string) bool {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	_, err = strconv.ParseUint(port, 10, 16)
	return err == nil
}
