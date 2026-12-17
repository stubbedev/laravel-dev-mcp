package queue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/ec2rolecreds"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"

	"github.com/stubbedev/laraveld/internal/laravel"
)

// Settings of an sqs queue connection, as laravel/framework 12.x's
// SqsConnector hands them to the AWS SDK's SqsClient.
const (
	sqsKeyKey         = "key"
	sqsKeySecret      = "secret"
	sqsKeyToken       = "token"
	sqsKeyCredentials = "credentials"
	sqsKeyProvider    = "provider"
	sqsKeyProfile     = "profile"
	sqsKeyRegion      = "region"
	sqsKeyEndpoint    = "endpoint"
	sqsKeySuffix      = "suffix"
)

// The credential providers SqsConnector::resolveCredentialProvider accepts.
const (
	sqsProviderECS      = "ecs"
	sqsProviderInstance = "instance"
)

// The environment variables the AWS SDK's default credential chain and region
// read, looked up as the app's env() sees them, since Laravel puts its env
// files into the PHP process's environment.
//
//nolint:gosec // names of environment variables, not credentials
const (
	awsAccessKeyIDEnv       = "AWS_ACCESS_KEY_ID"
	awsSecretAccessKeyEnv   = "AWS_SECRET_ACCESS_KEY"
	awsSessionTokenEnv      = "AWS_SESSION_TOKEN"
	awsProfileEnv           = "AWS_PROFILE"
	awsConfigFileEnv        = "AWS_CONFIG_FILE"
	awsCredentialsFileEnv   = "AWS_SHARED_CREDENTIALS_FILE"
	awsRegionEnv            = "AWS_REGION"
	awsContainerFullURIEnv  = "AWS_CONTAINER_CREDENTIALS_FULL_URI"
	awsContainerRelURIEnv   = "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI"
	awsContainerTokenEnv    = "AWS_CONTAINER_AUTHORIZATION_TOKEN"
	awsContainerTokenFile   = "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"
	awsContainerRelativeURL = "http://169.254.170.2" //nolint:revive // AWS serves the ECS credential endpoint over http
)

const (
	// sqsFIFOSuffix ends the name of a FIFO queue; SqsQueue::suffixQueue puts
	// the suffix before it.
	sqsFIFOSuffix = ".fifo"
	// sqsCallTimeout bounds one GetQueueAttributes call, its retries
	// included, when the caller's context allows longer.
	sqsCallTimeout = 30 * time.Second
)

var (
	errSQSProvider    = errors.New("invalid sqs credential provider")
	errSQSCredentials = errors.New("sqs credentials need a key and a secret")
	errSQSContainer   = errors.New("the ecs credential provider needs " + awsContainerRelURIEnv +
		" or " + awsContainerFullURIEnv)
	errSQSRegion    = errors.New("sqs queue connection resolves no region")
	errSQSAttribute = errors.New("sqs queue attribute")
)

// lookupEnv is a variable as the app's env() resolves it, and whether it is
// set.
type lookupEnv func(key string) (string, bool)

func (lookup lookupEnv) value(key string) string {
	value, _ := lookup(key)

	return value
}

// SQSQueues builds the URL of an sqs connection's queues.
type SQSQueues struct {
	prefix string
	suffix string
}

// SQSQueues is the connection's queue URL prefix and name suffix.
func (c Connection) SQSQueues() SQSQueues {
	return SQSQueues{
		prefix: laravel.ScalarString(c.config[laravel.PrefixKey]),
		suffix: laravel.ScalarString(c.config[sqsKeySuffix]),
	}
}

// URL is queue's URL as SqsQueue::getQueue builds it: a queue given as a URL
// as it is, any other name after the prefix with the suffix appended unless
// it already ends with it, before .fifo for a FIFO queue. An SQS queue name
// holds no colon, so a name with a scheme and host is a URL.
func (q SQSQueues) URL(queue string) string {
	if isURL(queue) {
		return queue
	}

	base := strings.TrimRight(q.prefix, "/") + "/"

	if name, fifo := strings.CutSuffix(queue, sqsFIFOSuffix); fifo {
		return base + finish(name, q.suffix) + sqsFIFOSuffix
	}

	return base + finish(queue, q.suffix)
}

func isURL(value string) bool {
	parsed, err := url.Parse(value)

	return err == nil && parsed.Scheme != "" && parsed.Host != ""
}

// finish is Str::finish: value ending in exactly one end, however many it
// ended with.
func finish(value, end string) string {
	if end == "" {
		return value
	}

	for strings.HasSuffix(value, end) {
		value = strings.TrimSuffix(value, end)
	}

	return value + end
}

// sqsCredentials is the credentials SqsConnector gives the SqsClient, as the
// options that load them.
type sqsCredentials interface {
	options(env lookupEnv) []func(*config.LoadOptions) error
}

// sqsStatic is a fixed key, secret and session token.
type sqsStatic struct {
	key, secret, token string
}

// sqsAnonymous signs no request, as credentials => false asks.
type sqsAnonymous struct{}

// sqsDefaultChain is the AWS SDK's default chain, under the profile when one
// is named.
type sqsDefaultChain struct {
	profile string
}

// sqsECS is the ECS container credential endpoint.
type sqsECS struct{}

// sqsInstance is the EC2 instance profile.
type sqsInstance struct{}

func (s sqsStatic) options(lookupEnv) []func(*config.LoadOptions) error {
	return []func(*config.LoadOptions) error{
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(s.key, s.secret, s.token)),
	}
}

func (sqsAnonymous) options(lookupEnv) []func(*config.LoadOptions) error {
	return []func(*config.LoadOptions) error{config.WithCredentialsProvider(aws.AnonymousCredentials{})}
}

// options load the default chain with what the app's environment sets of
// it: the environment's key, which the chain tries first, and the profile
// and files the shared config is read from. The chain's later sources read
// laraveld's own environment.
func (d sqsDefaultChain) options(env lookupEnv) []func(*config.LoadOptions) error {
	var opts []func(*config.LoadOptions) error

	key, secret := env.value(awsAccessKeyIDEnv), env.value(awsSecretAccessKeyEnv)
	if key != "" && secret != "" {
		opts = sqsStatic{key: key, secret: secret, token: env.value(awsSessionTokenEnv)}.options(env)
	}

	if profile := cmp.Or(d.profile, env.value(awsProfileEnv)); profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
	}

	if file := env.value(awsConfigFileEnv); file != "" {
		opts = append(opts, config.WithSharedConfigFiles([]string{file}))
	}

	if file := env.value(awsCredentialsFileEnv); file != "" {
		opts = append(opts, config.WithSharedCredentialsFiles([]string{file}))
	}

	return opts
}

func (sqsECS) options(env lookupEnv) []func(*config.LoadOptions) error {
	return []func(*config.LoadOptions) error{func(load *config.LoadOptions) error {
		endpoint := env.value(awsContainerFullURIEnv)
		if relative := env.value(awsContainerRelURIEnv); relative != "" {
			endpoint = awsContainerRelativeURL + relative
		}

		if endpoint == "" {
			return errSQSContainer
		}

		tokenFile := env.value(awsContainerTokenFile)
		load.Credentials = aws.NewCredentialsCache(endpointcreds.New(endpoint, func(opts *endpointcreds.Options) {
			opts.AuthorizationToken = env.value(awsContainerTokenEnv)
			if tokenFile != "" {
				opts.AuthorizationTokenProvider = containerTokenFile(tokenFile)
			}
		}))

		return nil
	}}
}

func (sqsInstance) options(lookupEnv) []func(*config.LoadOptions) error {
	return []func(*config.LoadOptions) error{
		config.WithCredentialsProvider(aws.NewCredentialsCache(ec2rolecreds.New())),
	}
}

// containerTokenFile reads the ECS authorization token from its file each
// time credentials are fetched, as the file is rotated.
type containerTokenFile string

func (f containerTokenFile) GetToken() (string, error) {
	token, err := os.ReadFile(string(f))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", awsContainerTokenFile, err)
	}

	return strings.TrimSpace(string(token)), nil
}

// sqsCredentialsOf is the credentials SqsConnector::connect resolves: the
// provider credentials names, else the connection's key and secret, else
// what credentials itself holds for the SqsClient, which is the default
// chain when it is unset.
//
//nolint:ireturn // the credentials are one of several sources
func sqsCredentialsOf(cfg map[string]any) (sqsCredentials, error) {
	raw := cfg[sqsKeyCredentials]
	settings, isArray := raw.(map[string]any)

	provider := raw
	if isArray {
		provider = settings[sqsKeyProvider]
	}

	if name, named := provider.(string); named {
		return sqsProvider(name)
	}

	key, secret := laravel.ScalarString(cfg[sqsKeyKey]), laravel.ScalarString(cfg[sqsKeySecret])
	if key != "" && secret != "" {
		return sqsStatic{key: key, secret: secret, token: laravel.ScalarString(cfg[sqsKeyToken])}, nil
	}

	if signs, isBool := raw.(bool); isBool && !signs {
		return sqsAnonymous{}, nil
	}

	switch {
	case raw == nil:
		return sqsDefaultChain{profile: laravel.ScalarString(cfg[sqsKeyProfile])}, nil
	case isArray:
		return sqsArrayCredentials(settings)
	default:
		return nil, fmt.Errorf("%w: %s is %v", errSQSProvider, sqsKeyCredentials, raw)
	}
}

//nolint:ireturn // the credentials are one of several sources
func sqsProvider(name string) (sqsCredentials, error) {
	switch name {
	case sqsProviderECS:
		return sqsECS{}, nil
	case sqsProviderInstance:
		return sqsInstance{}, nil
	default:
		return nil, fmt.Errorf("%w %q", errSQSProvider, name)
	}
}

func sqsArrayCredentials(settings map[string]any) (sqsStatic, error) {
	creds := sqsStatic{
		key:    laravel.ScalarString(settings[sqsKeyKey]),
		secret: laravel.ScalarString(settings[sqsKeySecret]),
		token:  laravel.ScalarString(settings[sqsKeyToken]),
	}

	if creds.key == "" || creds.secret == "" {
		return sqsStatic{}, fmt.Errorf("%w in %s", errSQSCredentials, sqsKeyCredentials)
	}

	return creds, nil
}

// sqsAttributesClient is the slice of the SQS client the probe uses.
type sqsAttributesClient interface {
	GetQueueAttributes(
		ctx context.Context,
		params *sqs.GetQueueAttributesInput,
		optFns ...func(*sqs.Options),
	) (*sqs.GetQueueAttributesOutput, error)
}

// sqsProbe reads each queue's approximate message counts.
type sqsProbe struct {
	client sqsAttributesClient
	queues SQSQueues
}

// sqsDepthAttributes are the counts SqsQueue::size adds up: visible messages
// are pending, messages in flight reserved and messages not due yet delayed.
//
//nolint:gochecknoglobals // the attributes every GetQueueAttributes call asks for
var sqsDepthAttributes = []types.QueueAttributeName{
	types.QueueAttributeNameApproximateNumberOfMessages,
	types.QueueAttributeNameApproximateNumberOfMessagesNotVisible,
	types.QueueAttributeNameApproximateNumberOfMessagesDelayed,
}

func openSQSProbe(ctx context.Context, p *laravel.Project, conn Connection) (*sqsProbe, error) {
	client, err := newSQSClient(ctx, p, conn)
	if err != nil {
		return nil, fmt.Errorf("queue connection %q: %w", conn.name, err)
	}

	return &sqsProbe{client: client, queues: conn.SQSQueues()}, nil
}

// newSQSClient is the SqsClient SqsConnector builds for conn: its
// credentials, its region (else the app's AWS_REGION, else the SDK's), and
// its endpoint when it sets one.
func newSQSClient(ctx context.Context, project *laravel.Project, conn Connection) (*sqs.Client, error) {
	creds, err := sqsCredentialsOf(conn.config)
	if err != nil {
		return nil, err
	}

	env := lookupEnv(project.LookupEnv)
	opts := creds.options(env)

	if region := cmp.Or(laravel.ScalarString(conn.config[sqsKeyRegion]), env.value(awsRegionEnv)); region != "" {
		opts = append(opts, config.WithRegion(region))
	}

	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("load the AWS config: %w", err)
	}

	if cfg.Region == "" {
		return nil, fmt.Errorf("%w: set %s or %s", errSQSRegion, sqsKeyRegion, awsRegionEnv)
	}

	endpoint := laravel.ScalarString(conn.config[sqsKeyEndpoint])

	return sqs.NewFromConfig(cfg, func(o *sqs.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	}), nil
}

// Depths asks every queue's attributes at once, one GetQueueAttributes call
// per queue, since SQS reads one queue per call. A queue that does not exist
// is an error, as it is to Laravel. SQS cannot tell when a delayed message
// becomes due.
func (s *sqsProbe) Depths(ctx context.Context, queues []string, _ time.Time) ([]Depth, error) {
	ctx, cancel := context.WithTimeout(ctx, sqsCallTimeout)
	defer cancel()

	depths := make([]Depth, len(queues))
	errs := make([]error, len(queues))

	var calls sync.WaitGroup

	for i, queue := range queues {
		calls.Go(func() { depths[i], errs[i] = s.depth(ctx, queue) })
	}

	calls.Wait()

	err := errors.Join(errs...)
	if err != nil {
		return nil, err
	}

	return depths, nil
}

func sqsCount(attributes map[string]string, name types.QueueAttributeName) (int64, error) {
	raw, ok := attributes[string(name)]
	if !ok {
		return 0, fmt.Errorf("%w %s is missing", errSQSAttribute, name)
	}

	count, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w %s is %q: %w", errSQSAttribute, name, raw, err)
	}

	return count, nil
}

// Close releases nothing: the SQS client holds no connection of its own
// beyond idle HTTP ones.
func (*sqsProbe) Close() error { return nil }

func (s *sqsProbe) depth(ctx context.Context, queue string) (Depth, error) {
	queueURL := s.queues.URL(queue)

	out, err := s.client.GetQueueAttributes(ctx, &sqs.GetQueueAttributesInput{
		QueueUrl:       aws.String(queueURL),
		AttributeNames: sqsDepthAttributes,
	})
	if err != nil {
		return Depth{}, fmt.Errorf("read sqs queue attributes (%s): %w", queueURL, err)
	}

	pending, pendingErr := sqsCount(out.Attributes, types.QueueAttributeNameApproximateNumberOfMessages)
	reserved, reservedErr := sqsCount(out.Attributes, types.QueueAttributeNameApproximateNumberOfMessagesNotVisible)
	delayed, delayedErr := sqsCount(out.Attributes, types.QueueAttributeNameApproximateNumberOfMessagesDelayed)

	err = errors.Join(pendingErr, reservedErr, delayedErr)
	if err != nil {
		return Depth{}, fmt.Errorf("read sqs queue attributes (%s): %w", queueURL, err)
	}

	return Depth{Queue: queue, Pending: pending, Reserved: reserved, Delayed: delayed, NextDue: time.Time{}}, nil
}
