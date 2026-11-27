package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var tagEscaper = strings.NewReplacer(`\`, `\\`, `,`, `\,`, `=`, `\=`, ` `, `\ `, "\n", " ", "\r", " ")

func escTag(s string) string {
	if s == "" {
		return "unknown"
	}
	return tagEscaper.Replace(s)
}

// line renders one InfluxDB line protocol point. VictoriaMetrics turns it into
// nstat_sendRate and nstat_receiveRate with the tags as labels.
func line(host, sender, receiver string, sendBps, recvBps float64, ts time.Time) string {
	return fmt.Sprintf("nstat,hosts=%s,sender=%s,receiver=%s sendRate=%s,receiveRate=%s %d",
		escTag(host), escTag(sender), escTag(receiver),
		strconv.FormatFloat(sendBps, 'f', 0, 64), strconv.FormatFloat(recvBps, 'f', 0, 64),
		ts.UnixNano())
}

func writeURL(influx, db string) string {
	if !strings.Contains(influx, "://") {
		influx = "http://" + influx
	}
	u := strings.TrimRight(influx, "/")
	if !strings.HasSuffix(u, "/write") {
		u += "/write"
	}
	if db != "" {
		u += "?db=" + url.QueryEscape(db)
	}
	return u
}

func post(c *http.Client, endpoint, body string) error {
	resp, err := c.Post(endpoint, "text/plain", strings.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}
