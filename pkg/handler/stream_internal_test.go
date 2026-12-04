// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/vault-api/pkg/stream"
)

// readUntilData collects SSE lines from body until one carries want or the
// deadline passes, so a test does not block on a stream that is designed never to
// close.
func readUntilData(body interface{ Read([]byte) (int, error) }, want string) []string {
	lines := make(chan string, 128)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(body)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		// The stream is expected to end on the test's own close, so a read error
		// here is not a failure; checking it keeps the scanner's error observable.
		_ = scanner.Err()
	}()
	var collected []string
	deadline := time.After(2 * time.Second)
	for {
		select {
		case line, open := <-lines:
			if !open {
				return collected
			}
			collected = append(collected, line)
			if strings.Contains(line, want) {
				return collected
			}
		case <-deadline:
			return collected
		}
	}
}

var _ = Describe("handleEvents", func() {
	It("replays the buffered events after since", func() {
		hub := stream.NewHub(10)
		hub.Publish(stream.Event{ID: "a"})
		hub.Publish(stream.Event{ID: "b"})

		server := httptest.NewServer(http.HandlerFunc(handleEvents(hub)))
		defer server.Close()

		response, err := http.Get(server.URL + "?since=1")
		Expect(err).To(BeNil())
		defer response.Body.Close()

		Expect(response.StatusCode).To(Equal(http.StatusOK))
		Expect(response.Header.Get("Content-Type")).To(Equal("text/event-stream"))
		lines := readUntilData(response.Body, `"id":"b"`)
		Expect(strings.Join(lines, "\n")).To(ContainSubstring(`"id":"b"`))
		Expect(strings.Join(lines, "\n")).NotTo(ContainSubstring(`"id":"a"`))
	})

	It("sends a resync when the buffer no longer reaches since", func() {
		hub := stream.NewHub(1)
		hub.Publish(stream.Event{ID: "a"})
		hub.Publish(stream.Event{ID: "b"})

		server := httptest.NewServer(http.HandlerFunc(handleEvents(hub)))
		defer server.Close()

		response, err := http.Get(server.URL + "?since=0")
		Expect(err).To(BeNil())
		defer response.Body.Close()

		lines := readUntilData(response.Body, "event: resync")
		Expect(strings.Join(lines, "\n")).To(ContainSubstring("event: resync"))
	})

	It("refuses a since that is not a number", func() {
		hub := stream.NewHub(10)

		server := httptest.NewServer(http.HandlerFunc(handleEvents(hub)))
		defer server.Close()

		response, err := http.Get(server.URL + "?since=nope")
		Expect(err).To(BeNil())
		defer response.Body.Close()

		Expect(response.StatusCode).To(Equal(http.StatusBadRequest))
	})

	It("delivers an event published after the server's write timeout", func() {
		hub := stream.NewHub(10)

		// A real server whose write deadline is far shorter than the stream's life,
		// which is what the handler has to neutralise: http.Server.WriteTimeout
		// bounds the whole response, so without the fix the frame written after it
		// fails and the connection closes before the client sees the change.
		server := httptest.NewUnstartedServer(http.HandlerFunc(handleEvents(hub)))
		server.Config.WriteTimeout = 150 * time.Millisecond
		server.Start()
		defer server.Close()

		response, err := http.Get(server.URL)
		Expect(err).To(BeNil())
		defer response.Body.Close()

		time.Sleep(300 * time.Millisecond)
		hub.Publish(stream.Event{ID: "late"})

		lines := readUntilData(response.Body, `"id":"late"`)
		Expect(strings.Join(lines, "\n")).To(ContainSubstring(`"id":"late"`))
	})

	It("serves the current sequence number", func() {
		hub := stream.NewHub(10)
		hub.Publish(stream.Event{ID: "a"})
		hub.Publish(stream.Event{ID: "b"})

		recorder := httptest.NewRecorder()
		handleEventSeq(
			hub,
		)(
			recorder,
			httptest.NewRequest(http.MethodGet, "/api/v1/events/seq", nil),
		)

		Expect(recorder.Code).To(Equal(http.StatusOK))
		Expect(recorder.Body.String()).To(ContainSubstring(`"seq":2`))
	})
})
