# 07 — Go Interfaces

## Purpose

These interfaces define the contracts between Anchor's components. Each boundary
gets a Go interface; implementations are injected at startup. Tests use mock
implementations of these interfaces.

## `S3Client`

```go
type S3Client interface {
    // GetObject returns nil, nil for a 404 (key not found).
    GetObject(ctx context.Context, key string) ([]byte, error)

    // DownloadTree copies all keys under prefix into destDir.
    DownloadTree(ctx context.Context, prefix string, destDir string) error
}
```

Real implementation: `aws-sdk-go-v2` S3 client.
Mock implementation: in-memory map for unit tests.

## `Runner`

```go
type Runner interface {
    // Apply runs ansible-playbook for the given node within treeDir.
    // The error is non-nil on a non-zero exit code; Result is filled either way.
    Apply(ctx context.Context, treeDir string, node string, hostname string) (Result, error)

    // Check runs the same invocation with --check --diff, also streaming
    // Ansible's output to out. Used by --dry (spec 09).
    Check(ctx context.Context, treeDir string, node string, hostname string, out io.Writer) (Result, error)
}

type Result struct {
    Duration     time.Duration
    ChangedCount *int   // nil when the recap could not be read
}
```

Real implementation: `os/exec` subprocess.
Mock implementation: configurable success/failure, duration and changed count.

## `StateStore`

```go
type StateStore interface {
    // Write records the result of an apply event.
    Write(ctx context.Context, record StateRecord) error
}

type StateRecord struct {
    ID            string        // full id (spec 13)
    Hostname      string
    Node          string
    SHA           string
    Status        string        // "success" / "failed" / "skipped"
    ApplyTime     time.Time
    DurationS     int
    Trigger       string        // "sha_change" / "reconcile"; empty for "skipped"
    ChangedCount  *int          // nil for "skipped" or unknown
    DaemonVersion string
    Error         string
    Networking    *Networking   // nil when collection failed or found nothing
    PublicKey     string        // base64 X25519 public key (spec 12)
}

type Networking struct {
    IP      map[string]string   // interface (or "default") → "10.0.1.15"
    Prefix  map[string]int      // interface (or "default") → 24
    Network map[string]string   // interface (or "default") → "10.0.1.0/24"
}
```

Real implementation: writes to both `state.json` and DynamoDB.
Mock implementation: captures records for assertion in tests.

## `NetworkInspector`

```go
type NetworkInspector interface {
    // Inspect returns the host's published networking (spec 10).
    // nil, nil when no interface qualifies.
    Inspect() (*Networking, error)
}
```

Real implementation: `net.Interfaces()` plus `/proc/net/route`.
Mock implementation: returns a fixed value or error.

## `fleet.DynamoAPI`

The table access of `anchor members` and `anchor forget` (spec 14), which read
and delete where `StateStore` only writes:

```go
type DynamoAPI interface {
    Query(ctx, *dynamodb.QueryInput, ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error)
    GetItem(ctx, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
    DeleteItem(ctx, *dynamodb.DeleteItemInput, ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error)
    BatchWriteItem(ctx, *dynamodb.BatchWriteItemInput, ...func(*dynamodb.Options)) (*dynamodb.BatchWriteItemOutput, error)
}
```

Real implementation: `*dynamodb.Client`, unwrapped.
Mock implementation: both tables in memory, serving the `node-index` and facts
partition queries with pagination, and able to return unprocessed batch items
or fail a call.

## `Config`

Not an interface — a plain struct loaded once at startup:

```go
type Config struct {
    Daemon  DaemonConfig
    S3      S3Config
    Ansible AnsibleConfig
    AWS     AWSConfig
    State   StateConfig
    Log     LogConfig
}

type DaemonConfig struct {
    Node         string
    PollInterval time.Duration
    WorkingDir   string
    Reconcile    bool            // default true when absent
}

type S3Config struct {
    Bucket string   // raw field value — may include prefix after first '/'
    BucketName string  // parsed: before first '/'
    KeyPrefix  string  // parsed: after first '/', empty if no '/'
}

type AWSConfig struct {
    Region          string
    AccessKeyID     string
    SecretAccessKey string
    Profile         string
}

type StateConfig struct {
    DynamoDBTable string
    TTLDays       int
}

type LogConfig struct {
    Level  string
    Format string
}
```

## Wiring

`main.go` builds concrete implementations and wires them together:

```go
key, _, _ := hostkey.LoadOrCreate(hostkey.DefaultPath) // spec 12; --dry uses Load
s3Client  := s3.NewAWSClient(cfg)
runner    := runner.NewAnsibleRunner(cfg, hostkey.DefaultPath)
store     := state.NewCompositeStore(cfg)   // local + DynamoDB
inspector := netinfo.NewInspector()

daemon := daemon.New(cfg, s3Client, runner, store, inspector, key.ID(), key.PublicKey())
daemon.Run(ctx)
```

`anchor members` and `anchor forget` load the config only, and pass a
`*dynamodb.Client` to `fleet.Members` / `fleet.Forget`; they never load the host
key.

The daemon core (`daemon.New`) depends only on the interfaces — not on any
concrete implementation. This makes the core fully testable with mocks.
