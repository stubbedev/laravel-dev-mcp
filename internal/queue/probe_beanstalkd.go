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
	"github.com/stubbedev/laraveld/internal/netconn"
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
// (retry_after) has passed back to ready, so its counts need no cutoffs. It
// keeps one connection, as netconn.Lazy keeps it.
type beanstalkdProbe struct {
	addr string
	conn *netconn.Lazy[*beanstalk.Conn]
}

func openBeanstalkdProbe(conn Connection) (*beanstalkdProbe, error) {
	addr, err := conn.BeanstalkdAddr()
	if err != nil {
		return nil, err
	}

	dial := func(ctx context.Context) (*beanstalk.Conn, error) { return beanstalk.Dial(ctx, addr) }

	return &beanstalkdProbe{addr: addr, conn: netconn.NewLazy(dial)}, nil
}

// Depths reads every queue's tube stats in one pipelined round trip: ready
// jobs are pending, reserved jobs reserved and delayed jobs delayed. A tube
// beanstalkd does not know holds no jobs.
func (b *beanstalkdProbe) Depths(ctx context.Context, queues []string, _ time.Time) ([]Depth, error) {
	if len(queues) == 0 {
		return []Depth{}, nil
	}

	stats, err := netconn.Do(ctx, b.conn, func(conn *beanstalk.Conn) (map[string]beanstalk.TubeStats, error) {
		return conn.StatsTubes(ctx, queues)
	})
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
	err := b.conn.Close()
	if err != nil {
		return fmt.Errorf("close the beanstalkd queue connection (%s): %w", b.addr, err)
	}

	return nil
}
