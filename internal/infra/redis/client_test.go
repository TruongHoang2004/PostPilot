package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	full     bool   // it takes no writes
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
	if s.full && !slices.Contains([]string{"GET", "MGET", "DEL"}, args[0]) {
		return "-OOM command not allowed when used memory > 'maxmemory'.\r\n"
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
	case "INCR", "DECR":
		n, err := strconv.Atoi(old)
		if exists && err != nil {
			return "-ERR value is not an integer or out of range\r\n"
		}
		n += map[string]int{"INCR": 1, "DECR": -1}[args[0]]
		s.values[key] = strconv.Itoa(n)
		return fmt.Sprintf(":%d\r\n", n)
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
			return Hold{Until: time.Unix(time.Now().Add(after).Unix(), 0).UTC(), Reason: reason, Wait: 90 * time.Second}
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

		if err := c.Release(ctx, "ours", "b"); err != nil {
			t.Fatal(err)
		}
		want(short, "b", "a")
		if err := c.Release(ctx, "ours", "nothing"); err != nil {
			t.Fatal(err)
		}

		hold("c", in(-time.Second, "over"))
		want(Hold{}, "c")
		hold("d", in(2*time.Second, "soon over"))
		time.Sleep(2100 * time.Millisecond)
		want(Hold{}, "d")
	})
}

// A hold is remembered for an hour after its end, unless it is forgotten.
func TestLastHold(t *testing.T) {
	onBoth(t, func(t *testing.T, c *Client) {
		ctx := t.Context()
		set := func(name string, after time.Duration) Hold {
			t.Helper()
			h := Hold{Until: time.Unix(time.Now().Add(after).Unix(), 0).UTC(), Reason: "đã hết lượt hôm nay", Wait: 4 * time.Minute}
			if err := c.Hold(ctx, name, h); err != nil {
				t.Fatal(err)
			}
			return h
		}
		want := func(name string, want Hold) {
			t.Helper()
			if got, err := c.LastHold(ctx, name); err != nil || got != want {
				t.Fatalf("%s: %+v, %v, want %+v", name, got, err, want)
			}
		}
		want("nothing", Hold{})
		stands, over := set("stands", time.Hour), set("over", -59*time.Minute)
		set("long over", -61*time.Minute)
		want("stands", stands)
		want("over", over)
		if c.useMemoryFallback { // it does not remove one by itself
			c.memKV[HoldKeyPrefix+"long over"] = fmt.Sprintf("%d 240 x", time.Now().Add(-61*time.Minute).Unix())
		}
		want("long over", Hold{})

		released := set("released", time.Hour)
		if err := c.Release(ctx, "ours", "released"); err != nil {
			t.Fatal(err)
		}
		if got, err := c.LastHold(ctx, "released"); err != nil || got.Stands() || time.Since(got.Until) > 5*time.Second || got.Wait != released.Wait/2 || got.Reason != released.Reason {
			t.Fatalf("released: %+v, %v", got, err)
		}
		if err := c.Release(ctx, "ours", "over"); err != nil {
			t.Fatal(err)
		}
		want("over", over)

		if err := c.Forget(ctx, "stands", "over", "released", "nothing"); err != nil {
			t.Fatal(err)
		}
		want("stands", stands)
		want("over", Hold{})
		want("released", Hold{})
	})
}

// After a hold one of the group may try, and the others of it wait until it is known whether the name can be used again.
func TestEnter(t *testing.T) {
	onBoth(t, func(t *testing.T, c *Client) {
		ctx := t.Context()
		hold := func(name string, after time.Duration) Hold {
			t.Helper()
			h := Hold{Until: time.Unix(time.Now().Add(after).Unix(), 0).UTC(), Reason: "vì " + name}
			if err := c.Hold(ctx, name, h); err != nil {
				t.Fatal(err)
			}
			return h
		}
		want := func(want Hold, names ...string) {
			t.Helper()
			got, err := c.Enter(ctx, time.Minute, "ours", names...)
			if off := got.Until.Sub(want.Until).Abs(); err != nil || got.Reason != want.Reason || off > 5*time.Second {
				t.Fatalf("%v: %+v, %v, want %+v", names, got, err, want)
			}
		}
		wait := func(name string) Hold { return Hold{Until: time.Now().Add(time.Minute), Reason: "vì " + name} }
		want(Hold{}, "a", "b")
		want(Hold{}, "a", "b") // never held: everybody may
		stands := hold("a", time.Hour)
		want(stands, "a", "b")
		want(stands, "b", "a")
		hold("a", -time.Minute)
		want(Hold{}, "a", "b")
		want(wait("a"), "a", "b")
		want(wait("a"), "a")
		want(Hold{}, "b")

		if err := c.Release(ctx, "ours", "a"); err != nil { // a person asks for another try
			t.Fatal(err)
		}
		want(Hold{}, "a")
		want(wait("a"), "a")
		if err := c.Forget(ctx, "a"); err != nil {
			t.Fatal(err)
		}
		want(Hold{}, "a")
		want(Hold{}, "a")

		for _, name := range []string{"d", "e"} {
			hold(name, -time.Minute)
		}
		want(Hold{}, "d", "e")
		want(wait("d"), "d")
		if err := c.Leave(ctx, "ours", "d", "e"); err != nil { // it has nothing to try with
			t.Fatal(err)
		}
		want(Hold{}, "e")
		want(wait("e"), "d", "e")
		want(Hold{}, "d") // which nobody tries because of e

		hold("f", -time.Second) // every group tries for itself, and the hold is everybody's
		want(Hold{}, "f")
		other := func(want bool) {
			t.Helper()
			if got, err := c.Enter(ctx, time.Minute, "theirs", "f"); err != nil || got.Stands() == want {
				t.Fatalf("the other group: %+v, %v", got, err)
			}
		}
		other(true)
		other(false)
		if err := c.Leave(ctx, "ours", "f"); err != nil {
			t.Fatal(err)
		}
		other(false)
		want(Hold{}, "f")
		hold("f", time.Hour)
		other(false)
		if err := c.Release(ctx, "ours", "f"); err != nil {
			t.Fatal(err)
		}
		want(Hold{}, "f")
		other(false)
		if err := c.Forget(ctx, "f"); err != nil {
			t.Fatal(err)
		}
		other(true)

		hold("c", -time.Second)
		if got, err := c.Enter(ctx, time.Second, "ours", "c"); err != nil || got.Stands() {
			t.Fatalf("%+v, %v", got, err)
		}
		time.Sleep(1100 * time.Millisecond) // the one who tried has not come back
		want(Hold{}, "c")

		for i := range 20 { // exactly one of them all, also when two names have to be asked for
			names := []string{fmt.Sprintf("account %d", i), fmt.Sprintf("application %d", i)}
			for _, name := range names {
				hold(name, -time.Second)
			}
			var let atomic.Int32
			var all sync.WaitGroup
			for range 10 {
				all.Go(func() {
					if got, err := c.Enter(ctx, time.Minute, "ours", names...); err != nil {
						t.Error(err)
					} else if !got.Stands() {
						let.Add(1)
					}
				})
			}
			all.Wait()
			if let.Load() != 1 {
				t.Fatalf("round %d: %d try at once", i, let.Load())
			}
		}
	})
}

// However many ask for a share at once, it is given as often as it may be, and only that is counted.
func TestTakeShare(t *testing.T) {
	onBoth(t, func(t *testing.T, c *Client) {
		var wait sync.WaitGroup
		var given atomic.Int32
		for range 20 {
			wait.Add(1)
			go func() {
				defer wait.Done()
				left, err := c.TakeShare(t.Context(), "a", 12, time.Hour)
				if err != nil {
					t.Error(err)
				}
				if left {
					given.Add(1)
				}
			}()
		}
		wait.Wait()
		if given.Load() != 12 {
			t.Errorf("given %d times, want 12", given.Load())
		}
		for name, tc := range map[string]struct {
			most int
			want bool
		}{"a": {13, true}, "b": {1, true}, "c": {0, false}} {
			if left, err := c.TakeShare(t.Context(), name, tc.most, time.Hour); err != nil || left != tc.want {
				t.Errorf("%s of %d: %v, %v", name, tc.most, left, err)
			}
		}
		for name, want := range map[string]int{"a": 13, "b": 1, "c": 0, "d": 0} {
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
		if _, err := c.TakeShare(t.Context(), "clips", 2, 48*time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, want := range map[string]time.Duration{"postpilot:hold:channel:1": time.Hour + time.Minute, "postpilot:share:clips": 48 * time.Hour} {
		left := time.Until(s.ends[key])
		if left > want+time.Second || left < want-10*time.Second {
			t.Errorf("%s ends in %s, want %s", key, left, want)
		}
	}
	if len(s.values) != 2 || s.values["postpilot:share:clips"] != "2" {
		t.Fatalf("stored %v", s.values)
	}
}

func TestHoldsAndSharesReportFailures(t *testing.T) {
	s, c := newServer(t)
	for _, value := range []string{"soon", "1766600000", "1766600000 a while"} {
		s.values["postpilot:hold:a"] = value
		if _, err := c.Held(t.Context(), "a"); err == nil {
			t.Errorf("%q is no hold: no error", value)
		}
	}
	s.values["postpilot:share:a"] = "many"
	if _, err := c.TakeShare(t.Context(), "a", 5, time.Hour); err == nil {
		t.Error("counting a value that is no number: no error")
	}
	if _, err := c.Share(t.Context(), "a"); err == nil {
		t.Error("reading a value that is no number: no error")
	}
	if err := c.Hold(t.Context(), "ended", Hold{Until: time.Now().Add(-time.Second), Reason: "x"}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.full = true
	s.mu.Unlock()
	if hold, err := c.Enter(t.Context(), time.Minute, "ours", "ended"); err == nil || !hold.Until.IsZero() {
		t.Errorf("nobody can be first in a Redis that takes no writes: %+v, %v", hold, err)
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
		if hold, err := client.Enter(ctx, time.Minute, "ours", "b"); err == nil || !hold.Until.IsZero() {
			t.Errorf("%s: Enter: %+v, %v", name, hold, err)
		}
		if hold, err := client.LastHold(ctx, "b"); err == nil || !hold.Until.IsZero() {
			t.Errorf("%s: LastHold: %+v, %v", name, hold, err)
		}
		if err := client.Leave(ctx, "ours", "b"); err == nil {
			t.Errorf("%s: Leave: no error", name)
		}
		if err := client.Release(ctx, "ours", "b"); err == nil {
			t.Errorf("%s: Release: no error", name)
		}
		if err := client.Forget(ctx, "b"); err == nil {
			t.Errorf("%s: Forget: no error", name)
		}
		if n, err := client.Share(ctx, "b"); err == nil || n != 0 {
			t.Errorf("%s: Share: %d, %v", name, n, err)
		}
		if left, err := client.TakeShare(ctx, "b", 5, time.Hour); err == nil || left {
			t.Errorf("%s: TakeShare: %v, %v", name, left, err)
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
