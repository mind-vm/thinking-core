// Package agentloopsql is a SQLite-backed agentloop.SessionStore and
// agentloop.StepStore: the durable counterpart to agentloopmem, for a
// CLI or a single-host service that wants sessions to outlive the
// process.
//
// It uses modernc.org/sqlite, a pure-Go driver, so a binary embedding
// this package still cross-compiles with nothing but GOOS and GOARCH.
//
// Both interfaces are implemented by one *Store over one database, so a
// session and its trace stay in a single file that can be copied,
// inspected with the sqlite3 CLI, or deleted wholesale.
//
// # Step ordering
//
// A step's Seq is its row's autoincrement id, so the log is ordered by
// insertion and one sequence serves every session in the file. A
// database created before Seq existed carries a step_index column; Open
// drops it, because it was NOT NULL with no default and its values were
// positions that repeated once a session outgrew the history window.
//
// # Runs
//
// Each step stores the RunID of the activation it belongs to. Open adds the
// column to an older database; steps from before read back with an empty
// RunID, which the loop treats as closed history.
package agentloopsql
