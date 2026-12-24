package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// server is a Redis with the few commands the tests need. It answers every connection from the same data.
type server struct {
	net.Listener
	mu       sync.Mutex
	values   map[string]string
	lists    map[string][]string
	ends     map[string]time.Time
	commands []string
	refuse   string // error text for every command
}

func newServer(t *testing.T) (*server, *Client) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{Listener: l, values: map[string]string{}, lists: map[string][]string{}, ends: map[string]time.Time{}}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s, NewClient(l.Addr().String(), "", 0)
}

func (s *server) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		command, err := readRESP(r)
		if err != nil {
			return
		}
		var args []string
		for _, a := range command.([]any) {
			args = append(args, a.(string))
		}
		if _, err := fmt.Fprint(conn, s.answer(args)); err != nil {
			return
		}
	}
}

func (s *server) answer(args []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, strings.Join(args, " "))
	if s.refuse != "" {
		return "-" + s.refuse + "\r\n"
	}
	key := args[1]
	if end, ok := s.ends[key]; ok && !end.After(time.Now()) {
		delete(s.values, key)
		delete(s.ends, key)
	}
	old, exists := s.values[key]
	switch args[0] {
	case "SET":
		if len(args) == 6 && args[5] == "NX" && exists {
			return "$-1\r\n"
		}
		ms, err := strconv.Atoi(args[4])
		if args[3] != "PX" || err != nil || ms <= 0 {
			return "-ERR syntax error\r\n"
		}
		s.values[key], s.ends[key] = args[2], time.Now().Add(time.Duration(ms)*time.Millisecond)
		return "+OK\r\n"
	case "MGET":
		answer := fmt.Sprintf("*%d\r\n", len(args)-1)
		for _, key := range args[1:] {
			if end, ok := s.ends[key]; ok && !end.After(time.Now()) {
				delete(s.values, key)
				delete(s.ends, key)
			}
			if value, ok := s.values[key]; ok {
				answer += fmt.Sprintf("$%d\r\n%s\r\n", len(value), value)
			} else {
				answer += "$-1\r\n"
			}
		}
		return answer
	case "GET":
		if !exists {
			return "$-1\r\n"
		}
		return fmt.Sprintf("$%d\r\n%s\r\n", len(old), old)
	case "SETEX":
		seconds, err := strconv.Atoi(args[2])
		if err != nil || seconds <= 0 {
			return "-ERR invalid expire time in 'setex' command\r\n"
		}
		s.values[key], s.ends[key] = args[3], time.Now().Add(time.Duration(seconds)*time.Second)
		return "+OK\r\n"
	case "DEL":
		delete(s.values, key)
		delete(s.ends, key)
		return fmt.Sprintf(":%d\r\n", map[bool]int{true: 1}[exists])
	case "LPUSH":
		s.lists[key] = append([]string{args[2]}, s.lists[key]...)
		return fmt.Sprintf(":%d\r\n", len(s.lists[key]))
	case "LLEN":
		return fmt.Sprintf(":%d\r\n", len(s.lists[key]))
	case "BRPOP": // without the waiting
		list := s.lists[key]
		if len(list) == 0 {
			return "*-1\r\n"
		}
		last := list[len(list)-1]
		s.lists[key] = list[:len(list)-1]
		return fmt.Sprintf("*2\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(key), key, len(last), last)
	case "INCR":
		n, err := strconv.Atoi(old)
		if exists && err != nil {
			return "-ERR value is not an integer or out of range\r\n"
		}
		s.values[key] = strconv.Itoa(n + 1)
		return fmt.Sprintf(":%d\r\n", n+1)
	}
	return "-ERR unknown command\r\n"
}

func onBoth(t *testing.T, test func(t *testing.T, c *Client)) {
	t.Run("memory", func(t *testing.T) { test(t, NewInMemoryClient()) })
	t.Run("server", func(t *testing.T) {
		_, c := newServer(t)
		test(t, c)
	})
}

func TestHold(t *testing.T) {
	onBoth(t, func(t *testing.T, c *Client) {
		ctx := t.Context()
		in := func(after time.Duration, reason string) Hold {
			return Hold{Until: time.Unix(time.Now().Add(after).Unix(), 0).UTC(), Reason: reason}
		}
		want := func(want Hold, names ...string) {
			t.Helper()
			if got, err := c.Held(ctx, names...); err != nil || got != want {
				t.Fatalf("%v: %+v, %v, want %+v", names, got, err, want)
			}
		}
		hold := func(name string, h Hold) {
			t.Helper()
			if err := c.Hold(ctx, name, h); err != nil {
				t.Fatal(err)
			}
		}
		long, short := in(time.Hour, "đã hết lượt hôm nay"), in(30*time.Minute, "")
		want(Hold{}, "a")
		hold("a", long)
		want(long, "a")
		want(Hold{}, "b")
		hold("a", short) // the last word counts
		want(short, "a")
		hold("b", long)
		want(long, "a", "nothing", "b")
		want(long, "b", "a")

		if err := c.Release(ctx, "b"); err != nil {
			t.Fatal(err)
		}
		want(short, "b", "a")
		if err := c.Release(ctx, "nothing"); err != nil {
			t.Fatal(err)
		}

		hold("c", in(-time.Second, "over"))
		want(Hold{}, "c")
		hold("d", in(2*time.Second, "soon over"))
		time.Sleep(2100 * time.Millisecond)
		want(Hold{}, "d")
	})
}

func TestCountShare(t *testing.T) {
	onBoth(t, func(t *testing.T, c *Client) {
		var wait sync.WaitGroup
		seen := make([]bool, 21)
		var mu sync.Mutex
		for range 20 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				n, err := c.CountShare(t.Context(), "a", time.Hour)
				mu.Lock()
				defer mu.Unlock()
				if err != nil || n < 1 || n > 20 || seen[n] {
					t.Errorf("count %d, %v", n, err)
					return
				}
				seen[n] = true
			}()
		}
		wait.Wait()
		if n, err := c.CountShare(t.Context(), "b", time.Hour); err != nil || n != 1 {
			t.Fatalf("another counter starts at %d, %v", n, err)
		}
		for name, want := range map[string]int{"a": 20, "b": 1, "c": 0} {
			if n, err := c.Share(t.Context(), name); err != nil || n != want {
				t.Errorf("share %s was used %d times, %v, want %d", name, n, err, want)
			}
		}
	})
}

// Whatever is written into the shared Redis gets an end.
func TestHoldsAndSharesExpire(t *testing.T) {
	s, c := newServer(t)
	if err := c.Hold(t.Context(), "channel:1", Hold{Until: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := c.CountShare(t.Context(), "clips", 48*time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, want := range map[string]time.Duration{"postpilot:hold:channel:1": time.Minute, "postpilot:share:clips": 48 * time.Hour} {
		left := time.Until(s.ends[key])
		if left > want+time.Second || left < want-10*time.Second {
			t.Errorf("%s ends in %s, want %s", key, left, want)
		}
	}
	if len(s.values) != 2 || s.values["postpilot:share:clips"] != "3" {
		t.Fatalf("stored %v", s.values)
	}
}

func TestHoldsAndSharesReportFailures(t *testing.T) {
	s, c := newServer(t)
	s.values["postpilot:hold:a"] = "soon"
	if _, err := c.Held(t.Context(), "a"); err == nil {
		t.Error("a value that is no time: no error")
	}
	s.values["postpilot:share:a"] = "many"
	if _, err := c.CountShare(t.Context(), "a", time.Hour); err == nil {
		t.Error("counting a value that is no number: no error")
	}
	if _, err := c.Share(t.Context(), "a"); err == nil {
		t.Error("reading a value that is no number: no error")
	}
	s.mu.Lock()
	s.refuse = "OOM command not allowed when used memory > 'maxmemory'."
	s.mu.Unlock()
	gone := NewClient("127.0.0.1:1", "", 0)
	for name, client := range map[string]*Client{"refused": c, "down": gone} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		if err := client.Hold(ctx, "b", Hold{Until: time.Now().Add(time.Hour)}); err == nil {
			t.Errorf("%s: Hold: no error", name)
		}
		if hold, err := client.Held(ctx, "b"); err == nil || !hold.Until.IsZero() {
			t.Errorf("%s: Held: %+v, %v", name, hold, err)
		}
		if err := client.Release(ctx, "b"); err == nil {
			t.Errorf("%s: Release: no error", name)
		}
		if n, err := client.Share(ctx, "b"); err == nil || n != 0 {
			t.Errorf("%s: Share: %d, %v", name, n, err)
		}
		if n, err := client.CountShare(ctx, "b", time.Hour); err == nil || n != 0 {
			t.Errorf("%s: CountShare: %d, %v", name, n, err)
		}
		cancel()
	}
}

func TestQueues(t *testing.T) {
	onBoth(t, func(t *testing.T, c *Client) {
		ctx := t.Context()
		tiers := []string{domain.QueueTierFast, domain.QueueTierHeavy, domain.QueueTierUpload}
		for _, tier := range tiers {
			for _, post := range []string{"first", "second"} {
				if err := c.EnqueuePublishJob(ctx, domain.PublishJobPayload{PostID: post + " " + tier, QueueTier: tier, RunID: "r"}); err != nil {
					t.Fatal(err)
				}
			}
		}
		for _, tier := range tiers {
			if n, err := c.QueueDepth(ctx, tier); err != nil || n != 2 {
				t.Fatalf("%s: depth %d, %v", tier, n, err)
			}
			for _, post := range []string{"first", "second"} {
				job, err := c.DequeuePublishJob(ctx, tier, 1)
				if err != nil || job.PostID != post+" "+tier || job.QueueTier != tier || job.RunID != "r" {
					t.Fatalf("%s: got %+v, %v, want the %s", tier, job, err, post)
				}
			}
		}
		if job, err := c.DequeuePublishJob(ctx, domain.QueueTierUpload, 1); !errors.Is(err, ErrQueueEmpty) {
			t.Fatalf("got %+v, %v from an empty queue", job, err)
		}
	})
}

// The keys are shared with processes of other versions and with the runbook.
func TestKeys(t *testing.T) {
	s, c := newServer(t)
	ctx := t.Context()
	for _, tier := range []string{domain.QueueTierFast, domain.QueueTierHeavy, domain.QueueTierUpload, "anything else"} {
		if err := c.EnqueuePublishJob(ctx, domain.PublishJobPayload{QueueTier: tier}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SaveChannelRateLimit(ctx, "321", domain.RateLimitUsage{CallCount: 95}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lists["postpilot:queue:fast"]) != 2 || len(s.lists["postpilot:queue:heavy"]) != 1 || len(s.lists["postpilot:queue:upload"]) != 1 {
		t.Errorf("lists %v", s.lists)
	}
	if left := time.Until(s.ends["postpilot:ratelimit:channel:321"]); left > 15*time.Minute || left < 14*time.Minute {
		t.Errorf("usage ends in %s", left)
	}
}

func TestChannelUsage(t *testing.T) {
	onBoth(t, func(t *testing.T, c *Client) {
		ctx, usage := t.Context(), domain.RateLimitUsage{CallCount: 28, TotalTime: 22, TotalCPUTime: 15}
		if got, err := c.GetChannelRateLimit(ctx, "321"); err != nil || got != (domain.RateLimitUsage{}) {
			t.Fatalf("unknown channel: %+v, %v", got, err)
		}
		if err := c.SaveChannelRateLimit(ctx, "321", usage); err != nil {
			t.Fatal(err)
		}
		if got, err := c.GetChannelRateLimit(ctx, "321"); err != nil || got != usage {
			t.Fatalf("got %+v, %v", got, err)
		}
		if err := c.DeleteChannelRateLimit(ctx, "321"); err != nil {
			t.Fatal(err)
		}
		if got, err := c.GetChannelRateLimit(ctx, "321"); err != nil || got != (domain.RateLimitUsage{}) {
			t.Fatalf("after its end: %+v, %v", got, err)
		}
	})
}
