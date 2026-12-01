// Package daemon boots executord in-process against the real postgres, with stand-ins for arkd,
// electrum and the emulator; it is the gate every slice passes.
package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/arkade-os/emulator/pkg/arkade"
	executorv1 "github.com/arkade-os/executor/api-spec/protobuf/gen/executor/v1"
	"github.com/arkade-os/executor/internal/config"
	"github.com/arkade-os/executor/internal/infrastructure/arkd"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type Daemon struct {
	Client        executorv1.ExecutorServiceClient
	Registry      executorv1.ExecutorServiceClient // on the admin port, which registers documents
	Admin         executorv1.AdminServiceClient
	RestURL       string
	AdminURL      string
	DB            *sql.DB
	Operator      *btcec.PublicKey
	Emulator      *btcec.PublicKey
	BatchCosigner *btcec.PublicKey
	Arkd          *ark
	Chain         *chain
	Emu           *emulator
	dsn           string
	stop          func()
}

// Defaults are off and the admin port takes no credentials unless an option says otherwise.
func Start(t *testing.T, opts ...func(*config.Config)) *Daemon {
	t.Helper()
	dsn := DatabaseURL()
	standin, chain := newArk(), newChain()
	standin.chain = chain
	return boot(
		t, dsn, ResetDatabase(t, dsn), standin, chain,
		&emulator{signer: newKey(3).PubKey(), key: newKey(3), ark: standin}, opts,
	)
}

func DatabaseURL() string {
	if dsn := os.Getenv("EXECUTOR_DATABASE_URL"); dsn != "" {
		return dsn
	}
	return "postgres://postgres@localhost:5432/executor?sslmode=disable"
}

func ResetDatabase(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), "DROP SCHEMA public CASCADE; CREATE SCHEMA public")
	require.NoError(t, err)
	return db
}

// ScriptNum is n as the hex of a script number, how templates take their integers.
func ScriptNum(n int64) string {
	b, _ := arkade.BigNumFromInt64(n).Bytes()
	return hex.EncodeToString(b)
}

func (d *Daemon) Stop() { d.stop() }

func (d *Daemon) Restart(t *testing.T, opts ...func(*config.Config)) *Daemon {
	t.Helper()
	d.stop()
	d.Arkd.mu.Lock()
	d.Arkd.SubscriptionSizes, d.Arkd.VtxosChunks = nil, nil
	d.Arkd.Submitted, d.Arkd.Finalized = nil, nil
	d.Arkd.mu.Unlock()
	d.Chain.ResetCalls()
	return boot(t, d.dsn, d.DB, d.Arkd, d.Chain, d.Emu, opts)
}

// WithRetryDelay is how long the coins of a failed attempt wait before another.
func WithRetryDelay(d time.Duration) func(*config.Config) {
	return func(c *config.Config) { c.RetryDelay = d }
}

// WithBanDuration is how long the coins of an intent a batch failed on keep out of the queue.
func WithBanDuration(d time.Duration) func(*config.Config) {
	return func(c *config.Config) { c.BanDuration = d }
}

// WithLandingWindow is how long a restarted daemon waits to see the coins of forfeited intents
// spent.
func WithLandingWindow(d time.Duration) func(*config.Config) {
	return func(c *config.Config) { c.LandingWindow = d }
}

// WithTemplateMaxFailures is how many failed attempts in a row disable a template.
func WithTemplateMaxFailures(n int) func(*config.Config) {
	return func(c *config.Config) { c.TemplateMaxFailures = n }
}

// WithSealingKey lets templates with secrets be registered.
func WithSealingKey(c *config.Config) { c.SealingKey = newKey(9) }

// WithDefaultTemplates registers the daemon's own templates and starts their streams.
func WithDefaultTemplates(c *config.Config) { c.DefaultTemplates = true }

// WithMaxDelegations caps the active delegations clients register and, apart from them, the ones
// streams spawn.
func WithMaxDelegations(clients, spawned int) func(*config.Config) {
	return func(c *config.Config) { c.MaxDelegations, c.MaxStreamChildren = clients, spawned }
}

// WithDelegationExpiry sets the shortest delegation lifetime, how often expired delegations are
// marked and how long after expiry a spawned one is deleted.
func WithDelegationExpiry(min, interval, pruneAfter time.Duration) func(*config.Config) {
	return func(c *config.Config) {
		c.MinDelegationExpiry, c.ExpiryInterval, c.PruneAfter = min, interval, pruneAfter
	}
}

// WithoutEmulator leaves arkd alone to emulate, as a daemon with no emulator URL does.
func WithoutEmulator(c *config.Config) { c.Emulator = nil }

func WithVtxosDelay(d time.Duration) func(*config.Config) {
	return func(c *config.Config) { c.Ark.(*ark).vtxosDelay = d }
}

// WithIdleEviction sets how old a client delegation that never held a coin makes room at the cap.
func WithIdleEviction(after time.Duration) func(*config.Config) {
	return func(c *config.Config) { c.EvictIdleAfter = after }
}

// WithPublicRateLimit caps the requests per second one client address may send to the public port.
func WithPublicRateLimit(perSecond int) func(*config.Config) {
	return func(c *config.Config) { c.PublicRateLimit = perSecond }
}

func Dial(t *testing.T, addr string) *grpc.ClientConn {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func FreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// TLV encodes values as records tagged from 1: tag[1] || length[2, big-endian] || value.
func TLV(values ...[]byte) []byte {
	var b []byte
	for i, v := range values {
		b = append(b, byte(i+1))
		b = binary.BigEndian.AppendUint16(b, uint16(len(v)))
		b = append(b, v...)
	}
	return b
}

// EnforcePayTo is covclaimd's covenant: the first output pays program at least the input's value.
func EnforcePayTo(t *testing.T, program []byte) []byte {
	t.Helper()
	s, err := txscript.NewScriptBuilder().
		AddOp(arkade.OP_PUSHCURRENTINPUTINDEX).
		AddOp(arkade.OP_DUP).AddOp(arkade.OP_INSPECTOUTPUTSCRIPTPUBKEY).
		AddOp(arkade.OP_1).
		AddOp(arkade.OP_EQUALVERIFY).AddData(program).AddOp(arkade.OP_EQUALVERIFY).
		AddOp(arkade.OP_INSPECTOUTPUTVALUE).
		AddOp(arkade.OP_PUSHCURRENTINPUTINDEX).AddOp(arkade.OP_INSPECTINPUTVALUE).
		AddOp(arkade.OP_GREATERTHANOREQUAL).Script()
	require.NoError(t, err)
	return s
}

// EmulatedByArkd is doc with every <EMULATOR_KEY:fn> its leaves name replaced by <OPERATOR_KEY:fn>,
// the key arkd's signer emulates with.
func EmulatedByArkd(doc []byte) []byte {
	return bytes.ReplaceAll(doc, []byte("<EMULATOR_KEY:"), []byte("<OPERATOR_KEY:"))
}

func boot(
	t *testing.T, dsn string, db *sql.DB, standin *ark, chain *chain, emu *emulator,
	opts []func(*config.Config),
) *Daemon {
	t.Helper()
	operator, batchCosigner := newKey(1), newKey(4)
	cfg := config.Default()
	cfg.Version, cfg.DatabaseURL, cfg.Port, cfg.AdminPort = "test", dsn, FreePort(t), FreePort(t)
	cfg.MaxDelegations, cfg.PruneAfter, cfg.PublicRateLimit, cfg.DefaultTemplates = 1000, 0, 0, false
	cfg.BatchCosignerKey, cfg.Ark, cfg.Indexer, cfg.Chain, cfg.Emulator = batchCosigner, standin, arkd.NewIndexer(
		standin,
		standin,
	), chain, emu
	for _, opt := range opts {
		opt(&cfg)
	}
	emulatorKey := emu.signer
	if cfg.Emulator == nil {
		emulatorKey = nil
	}
	standin.once.Do(func() { go standin.runSessions(t.Context()) })
	d, err := config.NewDaemon(context.Background(), cfg)
	require.NoError(t, err)
	go func() { _ = d.Server.Serve() }()
	t.Cleanup(d.Stop)

	conn := Dial(t, d.Server.PublicAddr())
	adminConn := Dial(t, d.Server.AdminAddr())
	return &Daemon{
		Client:        executorv1.NewExecutorServiceClient(conn),
		Registry:      executorv1.NewExecutorServiceClient(adminConn),
		Admin:         executorv1.NewAdminServiceClient(adminConn),
		RestURL:       "http://127.0.0.1:" + strconv.Itoa(cfg.Port),
		AdminURL:      "http://127.0.0.1:" + strconv.Itoa(cfg.AdminPort),
		DB:            db,
		Operator:      operator.PubKey(),
		Emulator:      emulatorKey,
		BatchCosigner: batchCosigner.PubKey(),
		Arkd:          standin,
		Chain:         chain,
		Emu:           emu,
		dsn:           dsn,
		stop:          d.Stop,
	}
}
