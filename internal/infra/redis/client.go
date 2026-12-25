package redis

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

const (
	QueueKeyFast   = "postpilot:queue:fast"
	QueueKeyHeavy  = "postpilot:queue:heavy"
	QueueKeyUpload = "postpilot:queue:upload"
	RateKeyPrefix  = "postpilot:ratelimit:channel:"

	HoldKeyPrefix  = "postpilot:hold:"
	FirstKeyPrefix = "postpilot:first:"
	ShareKeyPrefix = "postpilot:share:"
)

// ErrQueueEmpty is returned when BRPOP times out without receiving a job.
var ErrQueueEmpty = errors.New("redis queue empty timeout")

// Client provides a Redis connection via standard RESP (Redis Serialization Protocol),
// with memory storage available only through the explicit NewInMemoryClient test constructor.
type Client struct {
	addr     string
	password string
	db       int

	useMemoryFallback bool
	mu                sync.Mutex
	memLists          map[string][]string
	memKV             map[string]string
}

// NewClient creates a real Redis client. Callers must verify connectivity before serving work.
func NewClient(addr, password string, db int) *Client {
	c := &Client{
		addr:     addr,
		password: password,
		db:       db,
		memLists: make(map[string][]string),
		memKV:    make(map[string]string),
	}
	return c
}

// NewInMemoryClient creates an in-memory Redis client mock for testing.
func NewInMemoryClient() *Client {
	return &Client{
		useMemoryFallback: true,
		memLists:          make(map[string][]string),
		memKV:             make(map[string]string),
	}
}

func (c *Client) IsMemoryFallback() bool {
	return c.useMemoryFallback
}

func (c *Client) Ping(ctx context.Context) error {
	if c.useMemoryFallback {
		return nil
	}
	resp, err := c.execCommand(ctx, 3*time.Second, "PING")
	if err != nil {
		return err
	}
	if str, ok := resp.(string); ok && strings.EqualFold(str, "PONG") {
		return nil
	}
	return fmt.Errorf("unexpected PING response: %v", resp)
}

// queueOf names the list of a tier.
func queueOf(tier string) string {
	switch tier {
	case domain.QueueTierHeavy:
		return QueueKeyHeavy
	case domain.QueueTierUpload:
		return QueueKeyUpload
	}
	return QueueKeyFast
}

// EnqueuePublishJob pushes a publishing job payload into the queue of its tier.
func (c *Client) EnqueuePublishJob(ctx context.Context, payload domain.PublishJobPayload) error {
	queueKey := queueOf(payload.QueueTier)

	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	if c.useMemoryFallback {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.memLists[queueKey] = append(c.memLists[queueKey], string(raw))
		return nil
	}

	_, err = c.execCommand(ctx, 5*time.Second, "LPUSH", queueKey, string(raw))
	return err
}

// DequeuePublishJob pops a job from the queue (FIFO using RPOP / BRPOP).
func (c *Client) DequeuePublishJob(ctx context.Context, tier string, timeoutSec int) (*domain.PublishJobPayload, error) {
	queueKey := queueOf(tier)

	if c.useMemoryFallback {
		c.mu.Lock()
		list := c.memLists[queueKey]
		if len(list) == 0 {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(timeoutSec) * time.Second):
				return nil, ErrQueueEmpty
			}
		}
		item := list[0]
		c.memLists[queueKey] = list[1:]
		c.mu.Unlock()

		var job domain.PublishJobPayload
		if err := json.Unmarshal([]byte(item), &job); err != nil {
			return nil, err
		}
		return &job, nil
	}

	timeout := time.Duration(timeoutSec+5) * time.Second
	resp, err := c.execCommand(ctx, timeout, "BRPOP", queueKey, strconv.Itoa(timeoutSec))
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, ErrQueueEmpty
	}

	arr, ok := resp.([]any)
	if !ok || len(arr) < 2 {
		return nil, ErrQueueEmpty
	}

	valStr, ok := arr[1].(string)
	if !ok {
		return nil, errors.New("invalid BRPOP payload type")
	}

	var job domain.PublishJobPayload
	if err := json.Unmarshal([]byte(valStr), &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// QueueDepth returns the number of jobs waiting in the specified queue tier.
func (c *Client) QueueDepth(ctx context.Context, tier string) (int, error) {
	queueKey := queueOf(tier)

	if c.useMemoryFallback {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.memLists[queueKey]), nil
	}

	resp, err := c.execCommand(ctx, 3*time.Second, "LLEN", queueKey)
	if err != nil {
		return 0, err
	}
	if n, ok := resp.(int64); ok {
		return int(n), nil
	}
	return 0, nil
}

// SaveChannelRateLimit caches the rate limit usage for a channel in Redis with a 15-minute TTL.
func (c *Client) SaveChannelRateLimit(ctx context.Context, channelExternalID string, usage domain.RateLimitUsage) error {
	key := RateKeyPrefix + channelExternalID
	raw, _ := json.Marshal(usage)

	if c.useMemoryFallback {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.memKV[key] = string(raw)
		return nil
	}

	_, err := c.execCommand(ctx, 3*time.Second, "SETEX", key, "900", string(raw))
	return err
}

// GetChannelRateLimit reads cached channel rate limit usage from Redis.
func (c *Client) GetChannelRateLimit(ctx context.Context, channelExternalID string) (domain.RateLimitUsage, error) {
	key := RateKeyPrefix + channelExternalID
	var usage domain.RateLimitUsage

	if c.useMemoryFallback {
		c.mu.Lock()
		raw, ok := c.memKV[key]
		c.mu.Unlock()
		if !ok {
			return usage, nil
		}
		_ = json.Unmarshal([]byte(raw), &usage)
		return usage, nil
	}

	resp, err := c.execCommand(ctx, 3*time.Second, "GET", key)
	if err != nil || resp == nil {
		return usage, err
	}
	if raw, ok := resp.(string); ok && raw != "" {
		_ = json.Unmarshal([]byte(raw), &usage)
	}
	return usage, nil
}

// DeleteChannelRateLimit deletes the cached rate limit metrics for a channel upon channel deletion.
func (c *Client) DeleteChannelRateLimit(ctx context.Context, channelExternalID string) error {
	key := RateKeyPrefix + channelExternalID
	if c.useMemoryFallback {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.memKV, key)
		return nil
	}
	_, err := c.execCommand(ctx, 3*time.Second, "DEL", key)
	return err
}

// Hold is why a name is held, and until when. The zero Hold: it is not.
type Hold struct {
	Until  time.Time
	Reason string        // as operators read it
	Wait   time.Duration // the longest wait since the name was last forgotten
}

// Stands reports whether the hold has not ended yet.
func (h Hold) Stands() bool { return h.Until.After(time.Now()) }

// holdMemory is how long a hold is remembered after its end.
const holdMemory = time.Hour

// Hold marks a name as held, replacing an earlier mark.
func (c *Client) Hold(ctx context.Context, name string, hold Hold) error {
	left := time.Until(hold.Until) + holdMemory
	if left <= 0 {
		return nil
	}
	key, value := HoldKeyPrefix+name, fmt.Sprintf("%d %d %s", hold.Until.Unix(), hold.Wait/time.Second, hold.Reason)
	if c.useMemoryFallback {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.memKV[key] = value
		return nil
	}
	_, err := c.execCommand(ctx, 3*time.Second, "SET", key, value, "PX", strconv.FormatInt(left.Milliseconds()+1, 10))
	return err
}

// Held returns the hold on one of the names that ends last.
func (c *Client) Held(ctx context.Context, names ...string) (Hold, error) {
	holds, err := c.lastHolds(ctx, names)
	return latest(holds), err
}

func latest(holds map[string]Hold) (last Hold) {
	for _, hold := range holds {
		if hold.Stands() && hold.Until.After(last.Until) {
			last = hold
		}
	}
	return last
}

// Enter is Held for someone who wants to use the names; the zero Hold: go on. Whether a name can be used again after a
// hold is not known yet, so one of each group tries and the others of the group wait for pause, until the name is
// forgotten or held again, or the one that was let in leaves. Everybody has to give the names in the same order: of two
// that try, each would keep the other from going on.
func (c *Client) Enter(ctx context.Context, pause time.Duration, group string, names ...string) (Hold, error) {
	holds, err := c.lastHolds(ctx, names)
	if hold := latest(holds); err != nil || hold.Stands() {
		return hold, err
	}
	var taken []string
	for _, name := range names {
		ended, held := holds[name]
		if !held {
			continue
		}
		first, err := c.First(ctx, turn(group, name), pause)
		if err == nil && first {
			taken = append(taken, name)
			continue
		}
		_ = c.Leave(ctx, group, taken...)
		if err != nil {
			return Hold{}, err
		}
		return Hold{Until: time.Now().UTC().Add(pause), Reason: ended.Reason}, nil
	}
	return Hold{}, nil
}

// Leave is for someone whom Enter has let in and who does not use the names after all: the next one of the group may try.
// It does not look whose turn it is: after longer than the pause it may be another one's, and then two try at once.
func (c *Client) Leave(ctx context.Context, group string, names ...string) error {
	var err error
	for _, name := range names {
		err = errors.Join(err, c.ForgetFirst(ctx, turn(group, name)))
	}
	return err
}

func turn(group, name string) string { return name + ":" + group }

// First reports whether nobody else has asked it about the name within the time before.
func (c *Client) First(ctx context.Context, name string, within time.Duration) (bool, error) {
	key := FirstKeyPrefix + name
	if c.useMemoryFallback {
		c.mu.Lock()
		defer c.mu.Unlock()
		if until, err := time.Parse(time.RFC3339Nano, c.memKV[key]); err == nil && until.After(time.Now()) {
			return false, nil
		}
		c.memKV[key] = time.Now().Add(within).Format(time.RFC3339Nano)
		return true, nil
	}
	resp, err := c.execCommand(ctx, 3*time.Second, "SET", key, "1", "PX", strconv.FormatInt(within.Milliseconds(), 10), "NX")
	return resp != nil, err
}

// ForgetFirst makes the next one who asks First about the name the first.
func (c *Client) ForgetFirst(ctx context.Context, name string) error {
	return c.remove(ctx, FirstKeyPrefix+name)
}

// LastHold returns the last hold on a name, also one that has ended within the last hour.
func (c *Client) LastHold(ctx context.Context, name string) (Hold, error) {
	holds, err := c.lastHolds(ctx, []string{name})
	return holds[name], err
}

func (c *Client) lastHolds(ctx context.Context, names []string) (map[string]Hold, error) {
	command := []string{"MGET"}
	for _, name := range names {
		command = append(command, HoldKeyPrefix+name)
	}
	var values []any
	if c.useMemoryFallback {
		c.mu.Lock()
		for _, key := range command[1:] {
			values = append(values, c.memKV[key])
		}
		c.mu.Unlock()
	} else {
		resp, err := c.execCommand(ctx, 3*time.Second, command...)
		if err != nil {
			return nil, err
		}
		values, _ = resp.([]any)
	}
	holds := map[string]Hold{}
	for i, value := range values {
		text, _ := value.(string)
		if text == "" {
			continue
		}
		end, rest, _ := strings.Cut(text, " ")
		length, reason, _ := strings.Cut(rest, " ")
		until, err := strconv.ParseInt(end, 10, 64)
		wait, err2 := strconv.ParseInt(length, 10, 64)
		if err != nil || err2 != nil {
			return nil, fmt.Errorf("redis: %s is no hold", command[i+1])
		}
		hold := Hold{Until: time.Unix(until, 0).UTC(), Reason: reason, Wait: time.Duration(wait) * time.Second}
		if time.Since(hold.Until) < holdMemory { // the in-memory client never removes one
			holds[names[i]] = hold
		}
	}
	return holds, nil
}

// Release ends the hold on a name now, and the next one of the group may try. It stays remembered, but with half its wait:
// nobody has waited so long, so whoever is refused now and lets the wait grow twofold comes to the same one again.
func (c *Client) Release(ctx context.Context, group, name string) error {
	hold, err := c.LastHold(ctx, name)
	if err != nil || hold.Until.IsZero() {
		return err
	}
	if hold.Stands() {
		hold.Until, hold.Wait = time.Now(), hold.Wait/2
		if err := c.Hold(ctx, name, hold); err != nil {
			return err
		}
	}
	return c.Leave(ctx, group, name)
}

// Forget removes what is remembered of the holds on the names that have ended.
func (c *Client) Forget(ctx context.Context, names ...string) error {
	holds, err := c.lastHolds(ctx, names)
	for name, hold := range holds {
		if !hold.Stands() {
			err = errors.Join(err, c.remove(ctx, HoldKeyPrefix+name))
		}
	}
	return err
}

func (c *Client) remove(ctx context.Context, key string) error {
	if c.useMemoryFallback {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.memKV, key)
		return nil
	}
	_, err := c.execCommand(ctx, 3*time.Second, "DEL", key)
	return err
}

// Share returns how often a share was used.
func (c *Client) Share(ctx context.Context, name string) (int, error) {
	key := ShareKeyPrefix + name
	if c.useMemoryFallback {
		c.mu.Lock()
		defer c.mu.Unlock()
		n, _ := strconv.Atoi(c.memKV[key])
		return n, nil
	}
	resp, err := c.execCommand(ctx, 3*time.Second, "GET", key)
	if err != nil || resp == nil {
		return 0, err
	}
	text, _ := resp.(string)
	return strconv.Atoi(text)
}

// TakeShare counts one more use of a share that may be used most times, and reports whether one was left. A new counter
// lives for keep.
func (c *Client) TakeShare(ctx context.Context, name string, most int, keep time.Duration) (left bool, err error) {
	key := ShareKeyPrefix + name
	if c.useMemoryFallback {
		c.mu.Lock()
		defer c.mu.Unlock()
		n, _ := strconv.Atoi(c.memKV[key])
		if n >= most {
			return false, nil
		}
		c.memKV[key] = strconv.Itoa(n + 1)
		return true, nil
	}
	// The counter gets its end before its first value, so that none can stay for ever. INCR and DECR keep the end.
	if _, err := c.execCommand(ctx, 3*time.Second, "SET", key, "0", "PX", strconv.FormatInt(keep.Milliseconds(), 10), "NX"); err != nil {
		return false, err
	}
	resp, err := c.execCommand(ctx, 3*time.Second, "INCR", key)
	if err != nil {
		return false, err
	}
	n, ok := resp.(int64)
	if !ok {
		return false, fmt.Errorf("redis: unexpected INCR answer %v", resp)
	}
	if n <= int64(most) {
		return true, nil
	}
	_, _ = c.execCommand(ctx, 3*time.Second, "DECR", key) // a count that stays too high matters only after a raise
	return false, nil
}

// execCommand executes a Redis command complying with the RESP2 protocol over TCP socket.
func (c *Client) execCommand(ctx context.Context, timeout time.Duration, args ...string) (any, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", c.addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	reader := bufio.NewReader(conn)

	if c.password != "" {
		if err := writeRESPArray(conn, []string{"AUTH", c.password}); err != nil {
			return nil, err
		}
		if _, err := readRESP(reader); err != nil {
			return nil, fmt.Errorf("redis auth: %w", err)
		}
	}

	if c.db > 0 {
		if err := writeRESPArray(conn, []string{"SELECT", strconv.Itoa(c.db)}); err != nil {
			return nil, err
		}
		if _, err := readRESP(reader); err != nil {
			return nil, fmt.Errorf("redis select db: %w", err)
		}
	}

	if err := writeRESPArray(conn, args); err != nil {
		return nil, err
	}
	return readRESP(reader)
}

func writeRESPArray(w io.Writer, args []string) error {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("*%d\r\n", len(args)))
	for _, arg := range args {
		sb.WriteString(fmt.Sprintf("$%d\r\n%s\r\n", len(arg), arg))
	}
	_, err := io.WriteString(w, sb.String())
	return err
}

func readRESP(r *bufio.Reader) (any, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if len(line) == 0 {
		return nil, errors.New("empty RESP line")
	}

	prefix := line[0]
	payload := line[1:]

	switch prefix {
	case '+': // Simple String
		return payload, nil
	case '-': // Error
		return nil, fmt.Errorf("redis error: %s", payload)
	case ':': // Integer
		return strconv.ParseInt(payload, 10, 64)
	case '$': // Bulk String
		length, err := strconv.Atoi(payload)
		if err != nil {
			return nil, err
		}
		if length == -1 {
			return nil, nil
		}
		buf := make([]byte, length+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		return string(buf[:length]), nil
	case '*': // Array
		count, err := strconv.Atoi(payload)
		if err != nil {
			return nil, err
		}
		if count == -1 {
			return nil, nil
		}
		items := make([]any, count)
		for i := 0; i < count; i++ {
			val, err := readRESP(r)
			if err != nil {
				return nil, err
			}
			items[i] = val
		}
		return items, nil
	default:
		return nil, fmt.Errorf("unknown RESP prefix: %c", prefix)
	}
}
