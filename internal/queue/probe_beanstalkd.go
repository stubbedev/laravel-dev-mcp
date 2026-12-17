package queue

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/stubbedev/laraveld/internal/beanstalk"
	"github.com/stubbedev/laraveld/internal/laravel"
)

// Settings of a beanstalkd queue connection, as Laravel's
// BeanstalkdConnector reads them: host has no default, port defaults to
// beanstalkd's.
const (
	beanstalkdHostKey = "host"
	beanstalkdPortKey = "port"
)

var errBeanstalkdHost = errors.New("beanstalkd queue connection sets no " + beanstalkdHostKey)

// BeanstalkdAddr is the host:port of a beanstalkd queue's server.
func (c Connection) BeanstalkdAddr() (string, error) {
	host := laravel.ScalarString(c.config[beanstalkdHostKey])
	if host == "" {
		return "", fmt.Errorf("queue connection %q: %w", c.name, errBeanstalkdHost)
	}

	port := laravel.ScalarString(c.config[beanstalkdPortKey])
	if port == "" {
		port = strconv.Itoa(beanstalk.DefaultPort)
	}

	return net.JoinHostPort(host, port), nil
}

// beanstalkdProbe reads stats-tube of each queue's tube. beanstalkd moves a
// delayed job to ready once it is due and a reserved one whose time-to-run
// (retry_after) has passed back to ready, so its counts need no cutoffs.
type beanstalkdProbe struct {
	addr string
	conn *beanstalk.Conn
}

func openBeanstalkdProbe(conn Connection) (*beanstalkdProbe, error) {
	addr, err := conn.BeanstalkdAddr()
	if err != nil {
		return nil, err
	}

	return &beanstalkdProbe{addr: addr, conn: nil}, nil
}

// Depths reads every queue's tube stats in one pipelined round trip: ready
// jobs are pending, reserved jobs reserved and delayed jobs delayed. A tube
// beanstalkd does not know holds no jobs.
func (b *beanstalkdProbe) Depths(ctx context.Context, queues []string, _ time.Time) ([]Depth, error) {
	if len(queues) == 0 {
		return []Depth{}, nil
	}

	stats, err := b.stats(ctx, queues)
	if err != nil {
		return nil, fmt.Errorf("read beanstalkd queue depths (%s): %w", b.addr, err)
	}

	counts := make(map[string]Depth, len(stats))
	for name, tube := range stats {
		counts[name] = Depth{
			Queue:    name,
			Pending:  tube.Ready,
			Reserved: tube.Reserved,
			Delayed:  tube.Delayed,
			NextDue:  time.Time{},
		}
	}

	return depthsInOrder(queues, counts), nil
}

// Close closes the connection, if one is open.
func (b *beanstalkdProbe) Close() error {
	if b.conn == nil {
		return nil
	}

	err := b.conn.Close()
	b.conn = nil

	if err != nil {
		return fmt.Errorf("close the beanstalkd queue connection (%s): %w", b.addr, err)
	}

	return nil
}

// stats reads the tubes' stats on the open connection, dialing when there is
// none. A broken connection is replaced once.
func (b *beanstalkdProbe) stats(ctx context.Context, tubes []string) (map[string]beanstalk.TubeStats, error) {
	var stale error

	if b.conn != nil {
		stats, err := b.conn.StatsTubes(ctx, tubes)
		if err == nil {
			return stats, nil
		}

		stale = errors.Join(err, b.Close())
	}

	conn, err := beanstalk.Dial(ctx, b.addr)
	if err != nil {
		return nil, errors.Join(stale, err)
	}

	stats, err := conn.StatsTubes(ctx, tubes)
	if err != nil {
		return nil, errors.Join(stale, err, conn.Close())
	}

	b.conn = conn

	return stats, nil
}
