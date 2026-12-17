package queue

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/stubbedev/laraveld/internal/laravel"
	"github.com/stubbedev/laraveld/internal/laravel/laraveltest"
	"github.com/stubbedev/laraveld/internal/testfs"
)

const (
	sqsEndpointEnv = "LARAVELD_TEST_SQS_ENDPOINT"

	testSQSConn    = "sqs"
	testSQSKey     = "AKIDLARAVELD"
	testSQSSecret  = "laraveld-secret"
	testSQSToken   = "session"
	testSQSProfile = "dev"
	testSQSRegion  = "eu-west-1"
	testSQSAccount = "/000000000000"
	testSQSSuffix  = "-local"
	testSQSPrefix  = "https://sqs.eu-west-1.amazonaws.com/123456789012"

	testOtherSQSQueueURL = "https://sqs.us-east-1.amazonaws.com/123456789012/other"

	sqsTargetHeader       = "X-Amz-Target"
	sqsGetQueueAttributes = "AmazonSQS.GetQueueAttributes"
	sqsJSONContentType    = "application/x-amz-json-1.0"
	sqsNonExistentQueue   = `{"__type":"com.amazonaws.sqs#QueueDoesNotExist",` +
		`"message":"The specified queue does not exist."}`
	sqsQueryErrorHeader  = "X-Amzn-Query-Error"
	sqsQueryErrorNoQueue = "AWS.SimpleQueueService.NonExistentQueue;Sender"
	sqsTestVisibility    = 600
	sqsTestDelay         = 600
)

func TestSQSQueueURLIsBuiltAsSqsQueueDoes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		prefix, suffix, queue, want string
	}{
		{testSQSPrefix, "", testQueue, testSQSPrefix + "/" + testQueue},
		{testSQSPrefix + "/", "", testQueue, testSQSPrefix + "/" + testQueue},
		{testSQSPrefix, testSQSSuffix, testQueue, testSQSPrefix + "/" + testQueue + testSQSSuffix},
		{testSQSPrefix, testSQSSuffix, testQueue + testSQSSuffix, testSQSPrefix + "/" + testQueue + testSQSSuffix},
		{
			testSQSPrefix, testSQSSuffix, testQueue + testSQSSuffix + testSQSSuffix,
			testSQSPrefix + "/" + testQueue + testSQSSuffix,
		},
		{testSQSPrefix, testSQSSuffix, "orders.fifo", testSQSPrefix + "/orders-local.fifo"},
		{testSQSPrefix, testSQSSuffix, "orders-local.fifo", testSQSPrefix + "/orders-local.fifo"},
		{testSQSPrefix, testSQSSuffix, testOtherSQSQueueURL, testOtherSQSQueueURL},
		{"", "", testQueue, "/" + testQueue},
	}

	for _, test := range cases {
		if got := (SQSQueues{prefix: test.prefix, suffix: test.suffix}).URL(test.queue); got != test.want {
			t.Errorf("URL(%q) with prefix %q and suffix %q = %q, want %q",
				test.queue, test.prefix, test.suffix, got, test.want)
		}
	}
}

func TestSQSQueuesCastThePrefixAndSuffixAsPHPDoes(t *testing.T) {
	t.Parallel()

	conn := testConnection(DriverSQS)
	conn.config = map[string]any{laravel.PrefixKey: false, sqsKeySuffix: nil}

	if got := conn.SQSQueues().URL(testQueue); got != "/"+testQueue {
		t.Errorf("URL(%q) with 'prefix' => false = %q, want %q", testQueue, got, "/"+testQueue)
	}
}

func keyedStatic() sqsStatic { return sqsStatic{key: testSQSKey, secret: testSQSSecret, token: ""} }

func withKey(settings map[string]any) map[string]any {
	out := map[string]any{sqsKeyKey: testSQSKey, sqsKeySecret: testSQSSecret}
	maps.Copy(out, settings)

	return out
}

func TestSQSCredentialsResolveAsSqsConnectorDoes(t *testing.T) {
	t.Parallel()

	keyed := withKey(nil)

	cases := map[string]struct {
		cfg  map[string]any
		want sqsCredentials
	}{
		"key and secret": {keyed, keyedStatic()},
		"key, secret and token": {
			withKey(map[string]any{sqsKeyToken: testSQSToken}),
			sqsStatic{key: testSQSKey, secret: testSQSSecret, token: testSQSToken},
		},
		"a key without a secret": {
			map[string]any{sqsKeyKey: testSQSKey, sqsKeySecret: nil, sqsKeyProfile: testSQSProfile},
			sqsDefaultChain{profile: testSQSProfile},
		},
		"nothing":          {map[string]any{}, sqsDefaultChain{profile: ""}},
		"ecs over the key": {withKey(map[string]any{sqsKeyCredentials: sqsProviderECS}), sqsECS{}},
		"instance in an array": {
			map[string]any{sqsKeyCredentials: map[string]any{sqsKeyProvider: sqsProviderInstance}},
			sqsInstance{},
		},
		"false with a key":    {withKey(map[string]any{sqsKeyCredentials: false}), keyedStatic()},
		"false without a key": {map[string]any{sqsKeyCredentials: false}, sqsAnonymous{}},
		"an array with the key": {
			withKey(map[string]any{sqsKeyCredentials: map[string]any{sqsKeyKey: "other"}}),
			keyedStatic(),
		},
		"an array without a key": {map[string]any{sqsKeyCredentials: keyed}, keyedStatic()},
	}

	for name, test := range cases {
		got, err := sqsCredentialsOf(test.cfg)
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: sqsCredentialsOf = %#v, %v, want %#v", name, got, err, test.want)
		}
	}

	refused := map[string]map[string]any{
		"an unknown provider":          {sqsKeyCredentials: "env"},
		"an unknown provider in array": {sqsKeyCredentials: map[string]any{sqsKeyProvider: "env"}},
		"an array without a secret":    {sqsKeyCredentials: map[string]any{sqsKeyKey: testSQSKey}},
		"true":                         {sqsKeyCredentials: true},
	}

	for name, cfg := range refused {
		got, err := sqsCredentialsOf(cfg)
		if err == nil {
			t.Errorf("%s: sqsCredentialsOf = %#v, want an error", name, got)
		}
	}
}

func envOf(values map[string]string) lookupEnv {
	return func(key string) (string, bool) {
		value, ok := values[key]

		return value, ok
	}
}

func loadOptions(t *testing.T, creds sqsCredentials, env map[string]string) config.LoadOptions {
	t.Helper()

	var opts config.LoadOptions

	for _, apply := range creds.options(envOf(env)) {
		err := apply(&opts)
		if err != nil {
			t.Fatal(err)
		}
	}

	return opts
}

func TestSQSDefaultChainReadsTheAppsEnvironment(t *testing.T) {
	t.Parallel()

	const (
		configFile = "/app/aws/config"
		sharedFile = "/app/aws/shared"
	)

	opts := loadOptions(t, sqsDefaultChain{profile: ""}, map[string]string{
		awsAccessKeyIDEnv:     testSQSKey,
		awsSecretAccessKeyEnv: testSQSSecret,
		awsSessionTokenEnv:    testSQSToken,
		awsProfileEnv:         testSQSProfile,
		awsConfigFileEnv:      configFile,
		awsCredentialsFileEnv: sharedFile,
	})

	want := credentials.NewStaticCredentialsProvider(testSQSKey, testSQSSecret, testSQSToken)
	if !reflect.DeepEqual(opts.Credentials, want) || opts.SharedConfigProfile != testSQSProfile ||
		!reflect.DeepEqual(opts.SharedConfigFiles, []string{configFile}) ||
		!reflect.DeepEqual(opts.SharedCredentialsFiles, []string{sharedFile}) {
		t.Errorf("default chain options = %+v, want the env's key, profile and files", opts)
	}

	opts = loadOptions(t, sqsDefaultChain{profile: "configured"}, map[string]string{awsProfileEnv: testSQSProfile})
	if opts.Credentials != nil || opts.SharedConfigProfile != "configured" {
		t.Errorf("default chain options = %+v, want the configured profile and no fixed key", opts)
	}
}

func TestSQSECSCredentialsNeedAContainerEndpoint(t *testing.T) {
	t.Parallel()

	opts := loadOptions(t, sqsECS{}, map[string]string{awsContainerRelURIEnv: "/v2/credentials"})
	if opts.Credentials == nil {
		t.Error("ecs options set no credentials with a container endpoint")
	}

	var (
		empty config.LoadOptions
		ecs   sqsECS
	)

	for _, apply := range ecs.options(envOf(nil)) {
		err := apply(&empty)
		if !errors.Is(err, errSQSContainer) {
			t.Errorf("ecs options without a container endpoint = %v, want errSQSContainer", err)
		}
	}
}

// fakeSQS answers GetQueueAttributes for the queue URLs it knows, and
// refuses a request not signed with testSQSKey for testSQSRegion.
type fakeSQS struct {
	queues map[string]map[string]string
}

func startFakeSQS(t *testing.T, queues func(prefix string) map[string]map[string]string) string {
	t.Helper()

	fake := &fakeSQS{queues: nil}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	fake.queues = queues(srv.URL + testSQSAccount)

	return srv.URL
}

func (f *fakeSQS) ServeHTTP(writer http.ResponseWriter, req *http.Request) {
	auth := req.Header.Get("Authorization")
	if req.Header.Get(sqsTargetHeader) != sqsGetQueueAttributes ||
		!strings.Contains(auth, "Credential="+testSQSKey+"/") || !strings.Contains(auth, "/"+testSQSRegion+"/sqs/") {
		http.Error(writer, "unexpected target or signature: "+auth, http.StatusForbidden)

		return
	}

	var input struct {
		QueueURL string `json:"QueueUrl"` //nolint:tagliatelle // SQS's wire name
	}

	err := json.NewDecoder(req.Body).Decode(&input)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)

		return
	}

	writer.Header().Set("Content-Type", sqsJSONContentType)

	attributes, ok := f.queues[input.QueueURL]
	if !ok {
		writer.Header().Set(sqsQueryErrorHeader, sqsQueryErrorNoQueue)
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = writer.Write([]byte(sqsNonExistentQueue))

		return
	}

	err = json.NewEncoder(writer).Encode(map[string]map[string]string{"Attributes": attributes})
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
	}
}

func sqsAttributes(pending, reserved, delayed string) map[string]string {
	return map[string]string{
		string(types.QueueAttributeNameApproximateNumberOfMessages):           pending,
		string(types.QueueAttributeNameApproximateNumberOfMessagesNotVisible): reserved,
		string(types.QueueAttributeNameApproximateNumberOfMessagesDelayed):    delayed,
	}
}

func sqsQueueConfig(settings string) string {
	return `['connections' => ['` + testSQSConn + `' => ['driver' => 'sqs', ` + settings + `]]]`
}

func sqsProjectOn(t *testing.T, endpoint string) *laravel.Project {
	t.Helper()

	return newProject(t, sqsQueueConfig(`'key' => '`+testSQSKey+`', 'secret' => '`+testSQSSecret+
		`', 'region' => '`+testSQSRegion+`', 'endpoint' => '`+endpoint+`', 'prefix' => '`+endpoint+testSQSAccount+
		`', 'suffix' => '`+testSQSSuffix+`', 'queue' => '`+testQueue+`'`), `[]`)
}

func TestSQSDepthsReadEachQueuesAttributes(t *testing.T) {
	t.Parallel()

	endpoint := startFakeSQS(t, func(prefix string) map[string]map[string]string {
		return map[string]map[string]string{
			prefix + "/" + testQueue + testSQSSuffix:      sqsAttributes("4", "1", "2"),
			prefix + "/" + testEmptyQueue + testSQSSuffix: sqsAttributes("0", "0", "0"),
			testOtherSQSQueueURL:                          sqsAttributes("7", "0", "0"),
		}
	})

	probe := newTestProbe(t, sqsProjectOn(t, endpoint), testSQSConn)

	wantDepths(t, probe, []string{testQueue, testEmptyQueue, testOtherSQSQueueURL}, []Depth{
		{Queue: testQueue, Pending: 4, Reserved: 1, Delayed: 2, NextDue: time.Time{}},
		{Queue: testEmptyQueue, Pending: 0, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
		{Queue: testOtherSQSQueueURL, Pending: 7, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
	})
}

func TestSQSDepthsOfAMissingQueueIsAnError(t *testing.T) {
	t.Parallel()

	endpoint := startFakeSQS(t, func(string) map[string]map[string]string { return nil })
	probe := newTestProbe(t, sqsProjectOn(t, endpoint), testSQSConn)

	_, err := probe.Depths(t.Context(), []string{testQueue}, testTime())
	if err == nil || !strings.Contains(err.Error(), endpoint+testSQSAccount+"/"+testQueue+testSQSSuffix) {
		t.Fatalf("Depths of a missing queue = %v, want an error naming its URL", err)
	}
}

func TestSQSWithoutARegionIsAnError(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	testfs.Write(t, empty, "")

	for _, name := range []string{awsRegionEnv, "AWS_DEFAULT_REGION", awsProfileEnv} {
		t.Setenv(name, "")
	}

	t.Setenv(awsConfigFileEnv, empty)
	t.Setenv(awsCredentialsFileEnv, empty)

	keyOnly := phpConfigOpenTag + sqsQueueConfig(`'key' => '`+testSQSKey+`', 'secret' => '`+testSQSSecret+`'`) +
		phpConfigCloseTag
	queueFile := laravel.ConfigFilePaths("queue").App

	project := laraveltest.Project(t, laraveltest.Files{queueFile: keyOnly})
	probed, _ := resolvedWorker(t, project, testSQSConn).Probed()

	_, err := NewProbe(t.Context(), project, probed)
	if !errors.Is(err, errSQSRegion) {
		t.Fatalf("NewProbe without a region = %v, want errSQSRegion", err)
	}

	project = laraveltest.Project(t, laraveltest.Files{queueFile: keyOnly, ".env": awsRegionEnv + "=" + testSQSRegion})
	probed, _ = resolvedWorker(t, project, testSQSConn).Probed()

	_, err = NewProbe(t.Context(), project, probed)
	if err != nil {
		t.Fatalf("NewProbe with the app's %s = %v, want a probe", awsRegionEnv, err)
	}
}

// sqsServer is an SQS emulator's client, on queues of the test's own.
type sqsServer struct {
	endpoint string
	client   *sqs.Client
	prefix   string
}

func startSQSServer(t *testing.T) sqsServer {
	t.Helper()

	endpoint := envOrSkip(t, sqsEndpointEnv)

	var opts sqs.Options

	opts.Region = testSQSRegion
	opts.Credentials = credentials.NewStaticCredentialsProvider(testSQSKey, testSQSSecret, "")
	opts.BaseEndpoint = aws.String(endpoint)

	return sqsServer{endpoint: endpoint, client: sqs.New(opts), prefix: "laraveld-test-" + rand.Text() + "-"}
}

// create creates the queue called name and deletes it when the test ends.
func (s sqsServer) create(t *testing.T, name string) string {
	t.Helper()

	var input sqs.CreateQueueInput

	input.QueueName = aws.String(name)

	out, err := s.client.CreateQueue(t.Context(), &input)
	if err != nil {
		t.Fatalf("create sqs queue %s: %v", name, err)
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testWait)
		defer cancel()

		_, err := s.client.DeleteQueue(ctx, &sqs.DeleteQueueInput{QueueUrl: out.QueueUrl})
		if err != nil {
			t.Errorf("delete sqs queue %s: %v", name, err)
		}
	})

	return *out.QueueUrl
}

func (s sqsServer) send(t *testing.T, queueURL string, delay int32) {
	t.Helper()

	var input sqs.SendMessageInput

	input.QueueUrl = aws.String(queueURL)
	input.MessageBody = aws.String(laravelJob())
	input.DelaySeconds = delay

	_, err := s.client.SendMessage(t.Context(), &input)
	if err != nil {
		t.Fatalf("send to %s: %v", queueURL, err)
	}
}

func (s sqsServer) receive(t *testing.T, queueURL string) {
	t.Helper()

	var input sqs.ReceiveMessageInput

	input.QueueUrl = aws.String(queueURL)
	input.MaxNumberOfMessages = 1
	input.VisibilityTimeout = sqsTestVisibility

	out, err := s.client.ReceiveMessage(t.Context(), &input)
	if err != nil || len(out.Messages) != 1 {
		t.Fatalf("receive from %s: %v, %+v, want one message", queueURL, err, out)
	}
}

func TestSQSServerDepthsOfLaravelsQueues(t *testing.T) {
	t.Parallel()

	server := startSQSServer(t)
	queue, other := server.prefix+testQueue, server.prefix+testOtherQueue
	queueURL := server.create(t, queue+testSQSSuffix)
	otherURL := server.create(t, other)

	for range 3 {
		server.send(t, queueURL, 0)
	}

	server.send(t, queueURL, sqsTestDelay)
	server.receive(t, queueURL)
	server.send(t, otherURL, 0)

	probe := newTestProbe(t, sqsProjectOn(t, server.endpoint), testSQSConn)

	wantDepths(t, probe, []string{queue, otherURL}, []Depth{
		{Queue: queue, Pending: 2, Reserved: 1, Delayed: 1, NextDue: time.Time{}},
		{Queue: otherURL, Pending: 1, Reserved: 0, Delayed: 0, NextDue: time.Time{}},
	})
}
