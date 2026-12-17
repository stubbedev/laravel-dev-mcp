package queue

import (
	"cmp"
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

var errBeanstalkdHost = errors.New("beanstalkd queue connection sets no " + laravel.HostKey)

// BeanstalkdAddr is the host:port of a beanstalkd queue's server, as
// Laravel's BeanstalkdConnector reads them: host has no default, port
// defaults to beanstalkd's.
func (c Connection) BeanstalkdAddr() (string, error) {
	host := laravel.PHPString(c.config[laravel.HostKey])
	if host == "" {
		return "", fmt.Errorf("queue connection %q: %w", c.name, errBeanstalkdHost)
	}

	port := laravel.PHPString(c.config[laravel.PortKey])
	if port == "" {
		port = strconv.Itoa(beanstalk.DefaultPort)
	}

	return net.JoinHostPort(host, port), nil
}

// beanstalkdProbe reads stats-tube of each queue's tube. beanstalkd moves a
// delayed job to ready once it is due and a reserved one whose time-to-run
// (retry_after) has passed back to ready, so its counts need no cutoffs. It
// keeps one connection, as netconn.Lazy keeps it, made anew only after a
// failure that leaves it unusable.
type beanstalkdProbe struct {
	addr string
	conn *netconn.Lazy[*beanstalk.Conn]
}

// tubeStats is what one stats-tube call read: the stats, or the error of a
// call that left the connection usable, such as an error reply, which
// netconn.Do must not take for a broken connection.
type tubeStats struct {
	stats map[string]beanstalk.TubeStats
	err   error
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

	read, err := netconn.Do(ctx, b.conn, func(conn *beanstalk.Conn) (tubeStats, error) {
		stats, err := conn.StatsTubes(ctx, queues)
		if err != nil && conn.Usable() {
			return tubeStats{stats: nil, err: err}, nil
		}

		return tubeStats{stats: stats, err: nil}, err //nolint:wrapcheck // Depths names the server
	})

	err = cmp.Or(err, read.err)
	if err != nil {
		return nil, fmt.Errorf("read beanstalkd queue depths (%s): %w", b.addr, err)
	}

	counts := make(map[string]Depth, len(read.stats))
	for name, tube := range read.stats {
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
