package queue

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/beanstalk"
	"github.com/stubbedev/laraveld/internal/beanstalk/beanstalktest"
	"github.com/stubbedev/laraveld/internal/laravel"
)

const (
	beanstalkdAddrEnv = "LARAVELD_TEST_BEANSTALKD_ADDR"
	testBeanstalkConn = "beanstalkd"
)

func beanstalkdProject(t *testing.T, settings string) *laravel.Project {
	t.Helper()

	return newProject(
		t,
		`['connections' => ['`+testBeanstalkConn+`' => ['driver' => 'beanstalkd', `+settings+`]]]`,
		`[]`,
	)
}

func beanstalkdProjectOn(t *testing.T, addr string) *laravel.Project {
	t.Helper()

	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("beanstalkd address %q: %v", addr, err)
	}

	return beanstalkdProject(t, `'host' => '`+host+`', 'port' => `+port+`, 'queue' => 'default', 'retry_after' => 90`)
}

func TestBeanstalkdDepthsReadEveryTubeInOneRoundTrip(t *testing.T) {
	t.Parallel()

	srv := beanstalktest.Start(t)
	for _, body := range []string{"a", "b", "c"} {
		srv.Put(testQueue, body)
	}

	srv.Reserve(testQueue)
	srv.PutDelayed(testQueue, "later")
	srv.PutDelayed(testOtherQueue, "later")

	probe := newTestProbe(t, beanstalkdProjectOn(t, srv.Addr()), testBeanstalkConn)

	wantDepths(t, probe, []string{testEmptyQueue, testQueue, testOtherQueue}, []Depth{
		{Queue: testEmptyQueue, Pending: 0, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
		{Queue: testQueue, Pending: 2, Reserved: 1, Delayed: 1, NextDue: time.Time{}},
		{Queue: testOtherQueue, Pending: 0, Reserved: 0, Delayed: 1, NextDue: time.Time{}},
	})

	if trips := srv.RoundTrips(); trips != 1 {
		t.Errorf("Depths took %d round trips, want 1", trips)
	}
}

func TestBeanstalkdProbeKeepsItsConnectionAndReconnectsOnce(t *testing.T) {
	t.Parallel()

	srv := beanstalktest.Start(t)
	srv.Put(testQueue, "a")

	probe := newTestProbe(t, beanstalkdProjectOn(t, srv.Addr()), testBeanstalkConn)
	want := []Depth{{Queue: testQueue, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}}}

	wantDepths(t, probe, []string{testQueue}, want)
	wantDepths(t, probe, []string{testQueue}, want)

	srv.DropConnections()

	wantDepths(t, probe, []string{testQueue}, want)

	if trips := srv.RoundTrips(); trips != 3 {
		t.Errorf("%d round trips, want 3: one per Depths", trips)
	}
}

func TestBeanstalkdProbeKeepsItsConnectionAfterAFailureThatLeavesItUsable(t *testing.T) {
	t.Parallel()

	const failingQueue = "failing"

	srv := beanstalktest.Start(t)
	srv.Put(testQueue, "a")
	srv.Fail(failingQueue, "INTERNAL_ERROR")

	probe := newTestProbe(t, beanstalkdProjectOn(t, srv.Addr()), testBeanstalkConn)
	want := []Depth{{Queue: testQueue, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}}}

	wantDepths(t, probe, []string{testQueue}, want)

	for _, queues := range [][]string{{failingQueue, testQueue}, {"two words"}} {
		_, err := probe.Depths(t.Context(), queues, testTime())
		if err == nil {
			t.Errorf("Depths(%q) succeeded, want its error", queues)
		}
	}

	wantDepths(t, probe, []string{testQueue}, want)

	if accepted := srv.Accepted(); accepted != 1 {
		t.Errorf("%d connections, want 1: an error reply and an invalid tube name leave it usable", accepted)
	}
}

func TestBeanstalkdAddrDefaultsThePortButNotTheHost(t *testing.T) {
	t.Parallel()

	conn := resolvedWorker(t, beanstalkdProject(t, `'host' => 'jobs.test'`), testBeanstalkConn)

	addr, err := conn.BeanstalkdAddr()
	if want := "jobs.test:" + strconv.Itoa(beanstalk.DefaultPort); err != nil || addr != want {
		t.Errorf("BeanstalkdAddr() = %q, %v, want %q", addr, err, want)
	}

	project := beanstalkdProject(t, `'queue' => 'default'`)

	probed, _ := resolvedWorker(t, project, testBeanstalkConn).Probed()

	_, err = NewProbe(t.Context(), project, probed)
	if !errors.Is(err, errBeanstalkdHost) {
		t.Errorf("NewProbe without a host = %v, want errBeanstalkdHost", err)
	}
}

func TestBeanstalkdServerDepthsOfLaravelsJobs(t *testing.T) {
	t.Parallel()

	addr := envOrSkip(t, beanstalkdAddrEnv)
	server := beanstalktest.Dial(t, addr, testWait)
	prefix := "laraveld-test-" + rand.Text() + "-"
	queue, other, empty := prefix+testQueue, prefix+testOtherQueue, prefix+testEmptyQueue

	for range 3 {
		server.Put(queue, laravelJob(), 0)
	}

	server.Reserve(queue)
	server.Put(queue, laravelJob(), time.Hour)
	server.Put(other, laravelJob(), 0)

	probe := newTestProbe(t, beanstalkdProjectOn(t, addr), testBeanstalkConn)

	ctx, cancel := context.WithTimeout(t.Context(), testWait)
	defer cancel()

	got, err := probe.Depths(ctx, []string{empty, queue, other}, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	want := []Depth{
		{Queue: empty, Pending: 0, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
		{Queue: queue, Pending: 2, Reserved: 1, Delayed: 1, NextDue: time.Time{}},
		{Queue: other, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Depths =\n%+v\nwant\n%+v", got, want)
	}
}
