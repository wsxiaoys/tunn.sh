package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/store"
)

// errRefused is what the guard returns for a command outside the allowlist. It
// is returned before the command reaches Redis.
var errRefused = errors.New("census: read-only guard refused")

// readOnlyCommands are the commands census may issue. Anything else is
// refused. SCAN is used everywhere a listing is needed; KEYS is deliberately
// absent, so it is impossible to issue.
var readOnlyCommands = map[string]bool{
	"SCAN": true, "GET": true, "MGET": true, "HGET": true, "HMGET": true,
	"HGETALL": true, "HLEN": true, "EXISTS": true, "TYPE": true,
	"TTL": true, "PTTL": true, "SCARD": true, "SMEMBERS": true,
	"INFO": true, "PING": true, "SUBSCRIBE": true, "UNSUBSCRIBE": true,
}

// handshakeCommands are what go-redis itself sends when it opens or reopens a
// connection: HELLO (which carries AUTH), and a legacy AUTH / SELECT when the
// URL sets credentials or a database. The census never issues them, they touch
// no key, and refusing them would break every reconnect — so the guard admits
// exactly these three and nothing else. CLIENT is not here: census connects
// with RESP2 and no client identity, so the driver sends no CLIENT command.
var handshakeCommands = map[string]bool{
	"HELLO": true, "AUTH": true, "SELECT": true,
}

// readOnlyGuard is a go-redis Hook installed on the one client census uses, so
// no code path can issue a command outside the allowlist.
type readOnlyGuard struct{}

func (readOnlyGuard) DialHook(next redis.DialHook) redis.DialHook { return next }

func (readOnlyGuard) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if err := checkCommand(cmd); err != nil {
			return err
		}
		return next(ctx, cmd)
	}
}

func (readOnlyGuard) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if err := checkCommand(cmd); err != nil {
				return err
			}
		}
		return next(ctx, cmds)
	}
}

// checkCommand refuses any command not on the allowlist. SUBSCRIBE and
// UNSUBSCRIBE are allowed only for the one events channel.
func checkCommand(cmd redis.Cmder) error {
	name := strings.ToUpper(cmd.Name())
	if handshakeCommands[name] {
		return nil
	}
	if name == "SUBSCRIBE" || name == "UNSUBSCRIBE" {
		for _, arg := range cmd.Args()[1:] {
			if ch, ok := arg.(string); ok && ch != store.RedisEvents {
				return fmt.Errorf("%w: %s %s", errRefused, name, ch)
			}
		}
		return nil
	}
	if readOnlyCommands[name] {
		return nil
	}
	return fmt.Errorf("%w: %s", errRefused, name)
}

// Connection bounds, mirroring internal/store.ConnectRedis so a stalled Redis
// bounds this tool the same way it bounds an edge.
const (
	redisSocketTimeout = 5 * time.Second
	redisDialTimeout   = 5 * time.Second
	redisMaxRetries    = 3
	redisMinBackoff    = 10 * time.Millisecond
	redisMaxBackoff    = time.Second
	redisConnectWait   = 5 * time.Second
)

// newGuardedClient opens the one Redis client census uses, with the read-only
// guard installed before the first command. The URL carries the password; it
// is never logged or returned.
func newGuardedClient(rawURL string) (*redis.Client, error) {
	opt, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, fmt.Errorf("redis url: %w", err)
	}
	opt.ContextTimeoutEnabled = true
	opt.ReadTimeout = redisSocketTimeout
	opt.WriteTimeout = redisSocketTimeout
	opt.DialTimeout = redisDialTimeout
	opt.MaxRetries = redisMaxRetries
	opt.MinRetryBackoff = redisMinBackoff
	opt.MaxRetryBackoff = redisMaxBackoff
	// RESP2 and no client identity keep the connection handshake down to HELLO
	// alone, so the guard's handshake carve-out stays as small as possible.
	opt.Protocol = 2
	opt.DisableIdentity = true

	c := redis.NewClient(opt)
	c.AddHook(readOnlyGuard{})
	ctx, cancel := context.WithTimeout(context.Background(), redisConnectWait)
	defer cancel()
	if err := c.Ping(ctx).Err(); err != nil {
		c.Close()
		return nil, fmt.Errorf("redis: %w", err)
	}
	return c, nil
}
