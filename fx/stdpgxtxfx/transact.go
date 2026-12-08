// Package stdpgxtxfx provides database transactors.
package stdpgxtxfx

import (
	"strings"

	"github.com/advdv/stdgo/fx/stdpgxfx"
	"github.com/advdv/stdgo/stdfx"
	"github.com/advdv/stdgo/stdtx"
	"github.com/advdv/stdgo/stdtx/stdtxpgxv5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/peterldowns/pgtestdb"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Config configures the transact components.
type Config struct {
	TestMaxQueryCosts float64 `env:"TEST_MAX_QUERY_COSTS"`
	// ExecQueryLogLevel is the level at which transactions log each statement
	// they run, with its arguments. It defaults to debug, so the logs of a
	// service at info do not repeat every statement.
	ExecQueryLogLevel zapcore.Level `env:"EXEC_QUERY_LOG_LEVEL" envDefault:"debug"`
}

// Params describe fx params for creating the transactors.
type Params struct {
	fx.In
	Config
	RW             *pgxpool.Pool             `name:"rw"`
	RO             *pgxpool.Pool             `name:"ro"`
	TxBeginSQL     stdtxpgxv5.TxBeginSQLFunc `optional:"true"`
	OnCommitTxHook stdtxpgxv5.TxOnCommitFunc `optional:"true"`
}

// Result describes the fx components this package produces.
type Result struct {
	fx.Out
	ReadWrite *stdtx.Transactor[pgx.Tx] `name:"rw"`
	ReadOnly  *stdtx.Transactor[pgx.Tx] `name:"ro"`
}

// New provides the transactors.
func New(params Params) (Result, error) {
	// Both pools default to repeatable-read (the driver default). This is the strictest
	// isolation level that is accepted on Aurora hot standbys, so it must be used
	// uniformly to keep RW and RO behaving consistently across regions.
	opts := []stdtxpgxv5.Option{stdtxpgxv5.ExecQueryLoggingLevel(params.ExecQueryLogLevel)}
	if params.TxBeginSQL != nil {
		opts = append(opts, stdtxpgxv5.BeginWithSQL(params.TxBeginSQL))
	}

	if params.OnCommitTxHook != nil {
		opts = append(opts, stdtxpgxv5.OnTxCommit(params.OnCommitTxHook))
	}

	if params.TestMaxQueryCosts > 0 {
		opts = append(opts,
			stdtxpgxv5.TestForMaxQueryPlanCosts(params.TestMaxQueryCosts),
			stdtxpgxv5.DiscourageSeqScan(true),
		)
	}

	return Result{
		ReadWrite: stdtx.NewTransactor(stdtxpgxv5.New(params.RW, opts...)),
		ReadOnly: stdtx.NewTransactor(stdtxpgxv5.New(params.RO, append(opts, []stdtxpgxv5.Option{
			stdtxpgxv5.AccessMode(pgx.ReadOnly),
		}...)...)),
	}, nil
}

// Provide provides the standard read-write/read-only separation.
func Provide(applicationName string) fx.Option {
	return stdfx.ZapEnvCfgModule[Config]("stdpgxtxfx", New,

		// configure an application name for the connection. The "ro" pool's
		// host rewriting (for Aurora cluster endpoints) is handled by stdpgxfx.
		stdpgxfx.ProvideDeriver("rw", func(_ *zap.Logger, base *pgxpool.Config) *pgxpool.Config {
			base.ConnConfig.RuntimeParams["application_name"] = applicationName + "-rw"
			return base
		}),
		stdpgxfx.ProvideDeriver("ro", func(_ *zap.Logger, base *pgxpool.Config) *pgxpool.Config {
			base.ConnConfig.RuntimeParams["application_name"] = applicationName + "-ro"
			// Make read-only a property of the pool rather than only of the transactions the
			// read-only transactor begins, so queries on the pool outside a transaction (such
			// as health checks) can't write either. It goes in "options", after any options the
			// URL has, rather than in a startup parameter of its own: proxies such as Neon's pass
			// "options" on to the server but drop startup parameters they don't know.
			base.ConnConfig.RuntimeParams["options"] = strings.TrimSpace(
				base.ConnConfig.RuntimeParams["options"] + " -c default_transaction_read_only=on")
			return base
		}),
	)
}

// TestProvide provides project-specific transactor config to make it easy for any test package
// to interact with the database.
func TestProvide(applicationName, endRoleUsername, endRolePassword string) fx.Option {
	return fx.Options(
		Provide(applicationName),
		fx.Supply(
			&pgtestdb.Role{
				// role for migrations
				Username: "postgres", Password: "postgres",
			}, &stdpgxfx.EndRole{
				// role for actual testing code
				Username: endRoleUsername,
				Password: endRolePassword,
			}),
	)
}
