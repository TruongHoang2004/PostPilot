package redis

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// server is a Redis with the few commands the tests need. It answers every connection from the same data.
type server struct {
	net.Listener
	mu     sync.Mutex
	values map[string]string
	lists  map[string][]string
	ends   map[string]time.Time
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
	key := args[1]
	if end, ok := s.ends[key]; ok && !end.After(time.Now()) {
		delete(s.values, key)
		delete(s.ends, key)
	}
	old, exists := s.values[key]
	switch args[0] {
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

func TestQueues(t *testing.T) {
	onBoth(t, func(t *testing.T, c *Client) {
		ctx := t.Context()
		tiers := []string{domain.QueueTierFast, domain.QueueTierHeavy}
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
				job, err := c.DequeuePublishJob(ctx, tier, 0)
				if err != nil || job.PostID != post+" "+tier || job.QueueTier != tier || job.RunID != "r" {
					t.Fatalf("%s: got %+v, %v, want the %s", tier, job, err, post)
				}
			}
			if job, err := c.DequeuePublishJob(ctx, tier, 0); !errors.Is(err, ErrQueueEmpty) {
				t.Fatalf("%s: got %+v, %v from an empty queue", tier, job, err)
			}
		}
	})
}

// The keys are shared with processes of other versions and with the runbook.
func TestKeys(t *testing.T) {
	s, c := newServer(t)
	ctx := t.Context()
	for _, tier := range []string{domain.QueueTierFast, domain.QueueTierHeavy, "anything else"} {
		if err := c.EnqueuePublishJob(ctx, domain.PublishJobPayload{QueueTier: tier}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.SaveChannelRateLimit(ctx, "321", domain.RateLimitUsage{CallCount: 95}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.lists["postpilot:queue:fast"]) != 2 || len(s.lists["postpilot:queue:heavy"]) != 1 {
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
