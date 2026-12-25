// Package link is the connection of a program that the server cannot call: it connects by itself and asks for webhooks.
package link

import (
	"time"
)

const (
	// NextPath and the others are the paths of the server.
	NextPath   = "/link/next"
	resultPath = "/link/result"
	skipPath   = "/link/skip"
	// Prefix is the start of all of them.
	Prefix = "/link/"

	waitTime    = 25 * time.Second
	leaseTime   = 2 * time.Minute
	answerLimit = 64 << 10
	headLimit   = 1 << 20
)

// message is the first line of what the server sends. The body follows it as it is.
type message struct {
	Delivery   int64     `json:"delivery"`
	UID        string    `json:"id"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	ReceivedAt time.Time `json:"received_at"`
	Attempt    int       `json:"attempt"`
	Replay     bool      `json:"replay"`
	Head       []byte    `json:"head"`
	Size       int64     `json:"size"`
}

// result is what the client reports about a delivery.
type result struct {
	Delivery   int64     `json:"delivery"`
	StartedAt  time.Time `json:"started_at"`
	Duration   int64     `json:"duration_ms"`
	Status     int       `json:"status"`
	Error      string    `json:"error"`
	Answer     []byte    `json:"answer"`
	RetryAfter int64     `json:"retry_after_ms"`
}
