package beanstalk_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/stubbedev/laraveld/internal/beanstalk"
	"github.com/stubbedev/laraveld/internal/beanstalk/beanstalktest"
	"github.com/stubbedev/laraveld/internal/testnet"
	"github.com/stubbedev/laraveld/internal/testwait"
)

const (
	tubeDefault = "default"
	tubeEmails  = "emails"
	tubeMissing = "missing"
	silentWait  = 50 * time.Millisecond

	beanstalkdAddrEnv = "LARAVELD_TEST_BEANSTALKD_ADDR"
)

func dial(t *testing.T, addr string) *beanstalk.Conn {
	t.Helper()

	conn, err := beanstalk.Dial(t.Context(), addr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

func TestStatsTubesReadsTheTubesThatExistInOneRoundTrip(t *testing.T) {
	t.Parallel()

	srv := beanstalktest.Start(t)
	srv.Put(tubeDefault, "a")
	srv.Put(tubeDefault, "b")
	srv.Put(tubeDefault, "c")
	srv.Reserve(tubeDefault)
	srv.PutDelayed(tubeDefault, "later")
	srv.Put(tubeEmails, "mail")

	got, err := dial(t, srv.Addr()).StatsTubes(t.Context(), []string{tubeDefault, tubeMissing, tubeEmails})
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]beanstalk.TubeStats{
		tubeDefault: {Name: tubeDefault, Ready: 2, Reserved: 1, Delayed: 1},
		tubeEmails:  {Name: tubeEmails, Ready: 1, Reserved: 0, Delayed: 0},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("StatsTubes = %+v, want %+v", got, want)
	}

	if trips := srv.RoundTrips(); trips != 1 {
		t.Errorf("StatsTubes took %d round trips, want 1", trips)
	}
}

func TestPeekReadyReadsTheHeadOfEachTubeInOrder(t *testing.T) {
	t.Parallel()

	srv := beanstalktest.Start(t)
	srv.Put(tubeDefault, "first")
	srv.Put(tubeDefault, "second")
	srv.Put(tubeEmails, "mail")
	srv.PutDelayed(tubeMissing, "later")

	got, err := dial(t, srv.Addr()).PeekReady(t.Context(), []string{tubeEmails, tubeMissing, tubeDefault})
	if err != nil {
		t.Fatal(err)
	}

	want := []beanstalk.Job{
		{Tube: tubeEmails, ID: 3, Body: []byte("mail")},
		{Tube: tubeDefault, ID: 1, Body: []byte("first")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("PeekReady = %+v, want %+v", got, want)
	}

	if trips := srv.RoundTrips(); trips != 1 {
		t.Errorf("PeekReady took %d round trips, want 1", trips)
	}
}

func TestInvalidTubeNamesAreNeverSent(t *testing.T) {
	t.Parallel()

	srv := beanstalktest.Start(t)
	conn := dial(t, srv.Addr())

	for _, tube := range []string{"", "-leading-hyphen", "two words", "line\r\nbreak", string(make([]byte, 201))} {
		_, err := conn.StatsTubes(t.Context(), []string{tubeDefault, tube})
		if err == nil {
			t.Errorf("StatsTubes(%q) succeeded, want the tube name refused", tube)
		}
	}

	if trips := srv.RoundTrips(); trips != 0 {
		t.Errorf("%d round trips, want none for invalid tube names", trips)
	}
}

// replyWith answers the first command line with reply and then stays silent.
func replyWith(t *testing.T, reply string) string {
	t.Helper()

	listener := testnet.ListenEphemeral(t)
	ended := t.Context()

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}

		defer func() { _ = conn.Close() }()
		defer func() { <-ended.Done() }()

		_, err = bufio.NewReader(conn).ReadString('\n')
		if err != nil || reply == "" {
			return
		}

		_, _ = conn.Write([]byte(reply))
	}()

	return listener.Addr().String()
}

func TestAnErrorReplyIsAReplyError(t *testing.T) {
	t.Parallel()

	_, err := dial(t, replyWith(t, "INTERNAL_ERROR"+beanstalk.CRLF)).StatsTubes(t.Context(), []string{tubeDefault})

	var reply *beanstalk.ReplyError
	if !errors.As(err, &reply) || reply.Reply != "INTERNAL_ERROR" ||
		reply.Command != beanstalk.CommandStatsTube+" "+tubeDefault {
		t.Fatalf("StatsTubes = %v, want a ReplyError for INTERNAL_ERROR", err)
	}
}

func TestACallEndsAtItsDeadline(t *testing.T) {
	t.Parallel()

	conn := dial(t, replyWith(t, ""))

	ctx, cancel := context.WithTimeout(t.Context(), silentWait)
	defer cancel()

	_, err := conn.StatsTubes(ctx, []string{tubeDefault})
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("StatsTubes on a silent server = %v, want a deadline error", err)
	}
}

func TestACallEndsWhenItsContextIsCancelled(t *testing.T) {
	t.Parallel()

	conn := dial(t, replyWith(t, ""))

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(silentWait, cancel)

	_, err := conn.StatsTubes(ctx, []string{tubeDefault})
	if err == nil {
		t.Fatal("StatsTubes on a silent server succeeded after its context was cancelled")
	}
}

func TestRealServerStatsAndPeekReady(t *testing.T) {
	t.Parallel()

	addr := os.Getenv(beanstalkdAddrEnv)
	if addr == "" {
		t.Skipf("%s is not set", beanstalkdAddrEnv)
	}

	ctx, cancel := context.WithTimeout(t.Context(), testwait.Timeout)
	defer cancel()

	server := beanstalktest.Dial(t, addr, testwait.Timeout)
	tube, missing := "laraveld-test-"+rand.Text(), "laraveld-test-"+rand.Text()

	server.Put(tube, "first", 0)
	server.Put(tube, "second", 0)
	server.Put(tube, "later", time.Hour)
	server.Reserve(tube)

	conn := dial(t, addr)

	stats, err := conn.StatsTubes(ctx, []string{tube, missing})
	if err != nil {
		t.Fatal(err)
	}

	wantStats := map[string]beanstalk.TubeStats{tube: {Name: tube, Ready: 1, Reserved: 1, Delayed: 1}}
	if !reflect.DeepEqual(stats, wantStats) {
		t.Errorf("StatsTubes = %+v, want %+v", stats, wantStats)
	}

	jobs, err := conn.PeekReady(ctx, []string{missing, tube})
	if err != nil {
		t.Fatal(err)
	}

	if len(jobs) != 1 || jobs[0].Tube != tube || string(jobs[0].Body) != "second" {
		t.Errorf("PeekReady = %+v, want the second job of %s", jobs, tube)
	}
}
