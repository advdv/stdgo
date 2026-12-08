package stdpgxtxfx_test

import (
	"context"
	"strings"
	"testing"

	"github.com/advdv/stdgo/fx/stdpgxfx"
	"github.com/advdv/stdgo/fx/stdpgxfx/stdpgxtestfx"
	"github.com/advdv/stdgo/fx/stdpgxtxfx"
	"github.com/advdv/stdgo/fx/stdzapfx"
	"github.com/advdv/stdgo/internal/stdtestpg"
	"github.com/advdv/stdgo/stdctx"
	"github.com/advdv/stdgo/stdenvcfg"
	"github.com/advdv/stdgo/stdtx"
	"github.com/advdv/stdgo/stdtx/stdtxpgxv5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/peterldowns/pgtestdb"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestSetup(t *testing.T) {
	t.Parallel()

	ctx, ro, rw := setup(t)
	require.NotNil(t, ctx)
	require.NotNil(t, ro)
	require.NotNil(t, rw)
}

func testHook(logs *zap.Logger) (out struct {
	fx.Out
	stdtxpgxv5.TxBeginSQLFunc
},
) {
	out.TxBeginSQLFunc = func(_ context.Context, b *strings.Builder, _ pgx.Tx) (*strings.Builder, error) {
		logs.Info("hook called")
		return b, nil
	}

	return
}

func setup(tb testing.TB, other ...any) (context.Context, *stdtx.Transactor[pgx.Tx], *stdtx.Transactor[pgx.Tx]) {
	tb.Helper()

	return setupEnv(tb, nil, other...)
}

// setupEnv is like setup, with env as the environment.
func setupEnv(
	tb testing.TB, env map[string]string, other ...any,
) (context.Context, *stdtx.Transactor[pgx.Tx], *stdtx.Transactor[pgx.Tx]) {
	tb.Helper()

	var deps struct {
		fx.In
		*zap.Logger
		RW *stdtx.Transactor[pgx.Tx] `name:"rw"`
		RO *stdtx.Transactor[pgx.Tx] `name:"ro"`
	}

	app := fxtest.New(tb,
		stdenvcfg.ProvideExplicitEnvironment(env),
		stdzapfx.Fx(),
		stdzapfx.TestProvide(tb),
		stdpgxtestfx.Provide(tb, stdtestpg.Image, pgtestdb.NoopMigrator{}, stdpgxfx.NewPgxV5Driver(), "rw", "ro"),
		stdpgxtxfx.TestProvide("testapp", "postgres", "postgres"),
		fx.Provide(testHook),
		fx.Populate(&deps),
		fx.Populate(other...),
	)

	app.RequireStart()
	tb.Cleanup(app.RequireStop)

	ctx := tb.Context()
	ctx = stdctx.WithLogger(ctx, deps.Logger)

	return ctx, deps.RO, deps.RW
}

func TestReadOnlyPoolIsReadOnlyOutsideTransactions(t *testing.T) {
	t.Parallel()

	var deps struct {
		fx.In
		RW *pgxpool.Pool `name:"rw"`
		RO *pgxpool.Pool `name:"ro"`
	}

	setup(t, &deps)

	for _, tc := range []struct {
		name string
		pool *pgxpool.Pool
		want string
	}{
		{"rw", deps.RW, "off"},
		{"ro", deps.RO, "on"},
	} {
		var readOnly string
		require.NoError(t, tc.pool.QueryRow(t.Context(), `SHOW transaction_read_only`).Scan(&readOnly))
		require.Equal(t, tc.want, readOnly, tc.name)
	}
}

// The read-only pool keeps the options of its connection string, such as
// those a provider needs to route the connection, and adds its own to them.
func TestReadOnlyPoolKeepsConnectionOptions(t *testing.T) {
	t.Parallel()

	var deps struct {
		fx.In
		RO *pgxpool.Pool `name:"ro"`
	}

	app := fxtest.New(t,
		stdenvcfg.ProvideExplicitEnvironment(nil),
		stdzapfx.Fx(),
		stdzapfx.TestProvide(t),
		stdpgxtestfx.Provide(t, stdtestpg.Image, pgtestdb.NoopMigrator{}, stdpgxfx.NewPgxV5Driver(), "rw", "ro"),
		stdpgxtxfx.TestProvide("testapp", "postgres", "postgres"),
		fx.Decorate(func(base *pgxpool.Config) *pgxpool.Config {
			base.ConnConfig.RuntimeParams["options"] = "-c statement_timeout=4321"
			return base
		}),
		fx.Populate(&deps),
	)
	app.RequireStart()
	t.Cleanup(app.RequireStop)

	var readOnly, timeout string
	require.NoError(t, deps.RO.QueryRow(t.Context(),
		`SELECT current_setting('transaction_read_only'), current_setting('statement_timeout')`).Scan(&readOnly, &timeout))
	require.Equal(t, "on", readOnly)
	require.Equal(t, "4321ms", timeout)
}

// Transactions log the statements they run at debug, below the info level
// that services log at, unless configured otherwise.
func TestStatementLogLevel(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		env  map[string]string
		want int
	}{
		{"default", nil, 0},
		{"info", map[string]string{"STDPGXTXFX_EXEC_QUERY_LOG_LEVEL": "info"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var obs *observer.ObservedLogs

			ctx, _, rw := setupEnv(t, tc.env, &obs)

			require.NoError(t, stdtx.Transact0(ctx, rw, func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `SELECT 1`)

				return err
			}))

			require.Len(t, obs.FilterMessage("exec").FilterField(zap.String("sql", `SELECT 1`)).All(), tc.want)
		})
	}
}
