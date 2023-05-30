package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	MasterKey                                                                                                                                                                                   []byte
	RetryInitial, RetryMax, PendingInterval, FinalMargin                                                                                                                                        time.Duration
	HTTPConcurrency                                                                                                                                                                             int
	CorrelationStart                                                                                                                                                                            int64
	MaxDatabaseBytes                                                                                                                                                                            int64
	Port, DBURL, BaseURL, ProviderKey, ArchiveCustomerPath, ProviderTZ, TrustedProxy                                                                                                            string
	Pepper, CursorKey                                                                                                                                                                           []byte
	SendEnabled, InboundEnabled, StatusEnabled, AllowHTTP, AdmissionClosed                                                                                                                      bool
	PoolMax, PoolMin, BatchMax, BodyMax, SubmitWorkers, StatusWorkers, ProviderBatch, StatusBatch, ReportConcurrency, KeyRate, KeyBurst, IPRate, IPBurst, MaxPending, MaxAttempts, InboundPages int
	SendRate, RequestRate, StatusRate, InboundRate                                                                                                                                              int
	AcceptTimeout, ReportTimeout, HTTPTimeout, QueuePoll, Lease, VerifyAfter, InboundPoll, InboundOverlap, InboundWindow, UnknownAfter                                                          time.Duration
	InboundStart                                                                                                                                                                                time.Time
	Location                                                                                                                                                                                    *time.Location
}

func loadConfig() (c Config, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("invalid configuration: %v", r)
		}
	}()
	str := func(k, d string) string {
		if v, ok := os.LookupEnv(k); ok {
			return v
		}
		return d
	}
	integer := func(k string, d, min, max int) int {
		v, e := strconv.Atoi(str(k, strconv.Itoa(d)))
		if e != nil || v < min || v > max {
			panic(k)
		}
		return v
	}
	dur := func(k string, d, min, max time.Duration) time.Duration {
		v, e := time.ParseDuration(str(k, d.String()))
		if e != nil || v < min || v > max {
			panic(k)
		}
		return v
	}
	boolean := func(k string, d bool) bool {
		v, e := strconv.ParseBool(str(k, strconv.FormatBool(d)))
		if e != nil {
			panic(k)
		}
		return v
	}
	secret := func(k string) []byte {
		v, e := hex.DecodeString(str(k, ""))
		if e != nil || len(v) < 32 {
			panic(k + " must be at least 32 bytes hex")
		}
		return v
	}
	c.Port = str("APP_PORT", "8080")
	if _, e := strconv.ParseUint(c.Port, 10, 16); e != nil || c.Port == "0" {
		panic("APP_PORT")
	}
	c.DBURL = str("DATABASE_URL", "")
	if c.DBURL == "" {
		panic("DATABASE_URL")
	}
	c.Pepper = secret("API_KEY_PEPPER")
	c.CursorKey = secret("CURSOR_SECRET")
	c.BaseURL = strings.TrimRight(str("CANDOO_BASE_URL", "https://api.candoosms.com"), "/")
	c.ProviderKey = str("CANDOO_API_KEY", "")
	if c.ProviderKey != "" || str("PROVIDER_MASTER_KEY", "") != "" {
		c.MasterKey = secret("PROVIDER_MASTER_KEY")
		if bytes.Equal(c.MasterKey, c.Pepper) || bytes.Equal(c.MasterKey, c.CursorKey) {
			panic("PROVIDER_MASTER_KEY must be independent")
		}
		if len(c.MasterKey) != 32 {
			panic("PROVIDER_MASTER_KEY must be 32 bytes")
		}
	}
	c.AllowHTTP = boolean("ALLOW_INSECURE_PROVIDER_HTTP", false)
	u, e := url.Parse(c.BaseURL)
	if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" || (u.Scheme != "https" && !(c.AllowHTTP && u.Scheme == "http")) {
		panic("CANDOO_BASE_URL")
	}
	c.SendEnabled = boolean("CANDOO_SEND_ENABLED", false)
	c.StatusEnabled = boolean("CANDOO_STATUS_ENABLED", false)
	c.InboundEnabled = boolean("CANDOO_INBOUND_ENABLED", false)
	c.AdmissionClosed = boolean("ADMISSION_CLOSED", false)
	c.SendRate = integer("CANDOO_MESSAGES_PER_SECOND", 0, 0, 1000000)
	c.RequestRate = integer("CANDOO_REQUESTS_PER_SECOND", 0, 0, 100000)
	c.StatusRate = integer("CANDOO_STATUS_REQUESTS_PER_SECOND", 0, 0, 100000)
	c.InboundRate = integer("CANDOO_INBOUND_REQUESTS_PER_SECOND", 0, 0, 100000)
	if c.SendEnabled && (c.SendRate == 0 || c.RequestRate == 0 || !c.StatusEnabled) {
		panic("sending requires positive send/request rates and enabled status polling")
	}
	if c.StatusEnabled && c.StatusRate == 0 {
		panic("CANDOO_STATUS_REQUESTS_PER_SECOND")
	}
	if c.InboundEnabled && c.InboundRate == 0 {
		panic("CANDOO_INBOUND_REQUESTS_PER_SECOND")
	}
	if (c.SendEnabled || c.StatusEnabled) && len(c.MasterKey) != 32 {
		panic("PROVIDER_MASTER_KEY")
	}
	if c.InboundEnabled && c.ProviderKey == "" {
		panic("CANDOO_API_KEY")
	}
	c.ArchiveCustomerPath = str("CANDOO_ARCHIVE_CUSTOMER_PATH", "")
	if c.ArchiveCustomerPath != "" && (!strings.HasPrefix(c.ArchiveCustomerPath, "/api/") || !strings.Contains(c.ArchiveCustomerPath, "{date}") || strings.ContainsAny(c.ArchiveCustomerPath, "?#")) {
		panic("CANDOO_ARCHIVE_CUSTOMER_PATH")
	}
	c.ProviderTZ = str("CANDOO_TIMEZONE", "Asia/Tehran")
	c.Location, e = time.LoadLocation(c.ProviderTZ)
	if e != nil {
		panic("CANDOO_TIMEZONE")
	}
	c.TrustedProxy = str("TRUSTED_PROXY_CIDRS", "")
	c.PoolMax = integer("DB_POOL_MAX", 40, 4, 70)
	c.PoolMin = integer("DB_POOL_MIN", 8, 0, c.PoolMax)
	c.HTTPConcurrency = integer("HTTP_CONCURRENCY", 64, 16, 4096)
	c.CorrelationStart, e = strconv.ParseInt(str("CANDOO_CORRELATION_START", "0"), 10, 64)
	if e != nil || c.CorrelationStart < 0 || c.CorrelationStart > 8000000000000000 {
		panic("CANDOO_CORRELATION_START")
	}
	c.MaxDatabaseBytes, e = strconv.ParseInt(str("MAX_DATABASE_BYTES", "0"), 10, 64)
	if e != nil || c.MaxDatabaseBytes < 0 {
		panic("MAX_DATABASE_BYTES")
	}
	c.BatchMax = integer("PUBLIC_BATCH_MAX", 1000, 1, 1000)
	c.BodyMax = integer("HTTP_BODY_MAX_BYTES", 8388608, 1024, 8388608)
	c.SubmitWorkers = integer("SUBMIT_WORKERS", 16, 1, 64)
	c.StatusWorkers = integer("STATUS_WORKERS", 4, 1, 32)
	c.ProviderBatch = integer("PROVIDER_BATCH_MAX", 100, 1, 100)
	c.StatusBatch = integer("PROVIDER_STATUS_BATCH_MAX", 100, 1, 1000)
	c.ReportConcurrency = integer("REPORT_CONCURRENCY", 4, 1, 16)
	c.KeyRate = integer("KEY_REQUESTS_PER_SECOND", 100, 1, 100000)
	c.KeyBurst = integer("KEY_BURST", 100, 1, 100000)
	c.IPRate = integer("IP_REQUESTS_PER_SECOND", 200, 1, 100000)
	c.IPBurst = integer("IP_BURST", 200, 1, 100000)
	c.MaxPending = integer("MAX_PENDING_JOBS", 1000000, 1000, 100000000)
	c.MaxAttempts = integer("MAX_SUBMIT_ATTEMPTS", 5, 1, 20)
	c.InboundPages = integer("INBOUND_MAX_PAGES_PER_TICK", 20, 1, 1000)
	c.AcceptTimeout = dur("ACCEPT_TIMEOUT", 5*time.Second, time.Second, time.Minute)
	c.ReportTimeout = dur("REPORT_TIMEOUT", 10*time.Second, time.Second, time.Minute)
	c.HTTPTimeout = dur("PROVIDER_HTTP_TIMEOUT", 10*time.Second, time.Second, time.Minute)
	c.QueuePoll = dur("QUEUE_POLL_INTERVAL", 100*time.Millisecond, 10*time.Millisecond, time.Minute)
	c.Lease = dur("JOB_LEASE", 60*time.Second, 10*time.Second, 10*time.Minute)
	if c.Lease < 3*c.HTTPTimeout+5*time.Second {
		panic("JOB_LEASE must exceed 3 HTTP timeouts + 5s")
	}
	c.VerifyAfter = dur("CANDOO_STATUS_INITIAL_DELAY", 18*time.Hour, time.Second, 24*time.Hour)
	c.InboundPoll = dur("INBOUND_POLL_INTERVAL", time.Minute, time.Second, time.Hour)
	c.InboundOverlap = dur("INBOUND_OVERLAP", 24*time.Hour, time.Minute, 7*24*time.Hour)
	c.InboundWindow = dur("INBOUND_WINDOW", time.Hour, time.Minute, 24*time.Hour)
	c.UnknownAfter = dur("CANDOO_STATUS_RETENTION", 24*time.Hour, time.Minute, 24*time.Hour)
	c.RetryInitial = dur("CANDOO_STATUS_RETRY_INITIAL", time.Minute, time.Second, time.Hour)
	c.RetryMax = dur("CANDOO_STATUS_RETRY_MAX", 30*time.Minute, time.Second, 6*time.Hour)
	c.PendingInterval = dur("CANDOO_STATUS_PENDING_INTERVAL", 15*time.Minute, time.Second, 6*time.Hour)
	c.FinalMargin = dur("CANDOO_STATUS_FINAL_MARGIN", 5*time.Minute, time.Second, time.Hour)
	if c.VerifyAfter+c.FinalMargin >= c.UnknownAfter || c.RetryInitial > c.RetryMax {
		panic("invalid status retry window")
	}
	start := str("INBOUND_START_AT", "")
	if start != "" {
		c.InboundStart, e = time.Parse(time.RFC3339, start)
		if e != nil {
			panic("INBOUND_START_AT")
		}
	} else if c.InboundEnabled {
		panic("INBOUND_START_AT required when inbound enabled")
	}
	return c, nil
}
