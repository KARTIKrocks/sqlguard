# AGENTS.md

This file provides guidance to AI coding agents (Claude Code and any other
agent that reads `AGENTS.md`) when working with code in this repository.

## Commands

Use the Makefile targets; `make help` lists them all. The non-obvious part is
that **every all-modules target loops over the nine modules** — `go test ./...`
(and `go build`/`go vet`/`go mod tidy`) from root does NOT reach `integrations/*`
or `parsers/*`, which are separate Go modules. The `MODULES` variable drives the
loop so a target can't silently skip a satellite.

- `make all` — `tidy fmt vet lint build test` across all modules.
- `make ci` — the CI pipeline: `fmt-check vet lint vuln test-race lint-docs`.
- `make build` — `go build ./...` in every module (compile check). `make cli` builds the `bin/sqlguard` binary; `make install` installs it.
- `make test` — `go test -count=1 ./...` in every module. `make test-race` adds `-race`; `make coverage` writes a merged `coverage.out`.
- `make lint` — `golangci-lint run` in every module (config in `.golangci.yml`, v2 schema). `make fmt` / `make fmt-check` run `gofmt -s` + `goimports`.
- `make tidy` — `go mod tidy` across all nine modules. Run after any dependency change; tidying only the root leaves the others stale. `make tidy-check` fails (without leaving the change behind) if any module's go.mod/go.sum is stale — CI hygiene, not part of `all`/`ci`.
- `make vuln` — `govulncheck` in every module, filtered to advisories the code actually reaches. Needs network access (fetches the advisory database each run).
- `make lint-docs` / `make lint-docs-fix` — markdownlint over every `.md` in the repo (config: `.markdownlint-cli2.jsonc`). Needs Node; the binary comes from `website/node_modules`, installed on first use. Part of `ci`, not `all`.
- `make setup` — installs pinned `golangci-lint` / `goimports` / `govulncheck` if missing (a prereq of `lint`/`fmt`/`vuln`). `make print-golangci-lint-version` / `make print-govulncheck-version` print the pinned versions so CI resolves them from here instead of a second hardcoded copy.
- The committed `go.work` makes every satellite compile against this tree, not the published core it `require`s — so a breaking change to `analyzer/`/`middleware/` fails their tests. No `go.mod` here has a `replace`. Use `GOWORK=off` to see a consumer's build. Releasing is manual (see CONTRIBUTING.md).
- `make db-up` / `make test-integration` / `make db-down` — run `explain/` against live Postgres, MySQL and MariaDB (`test/integration/`, behind the `integration` build tag).

CI (`.github/workflows/ci.yml`) runs the root and each satellite module individually too.

Run a single test: `go test ./middleware/ -run TestDriver_QueryDetectsSelectStar -count=1`. Use `-race` for anything touching `middleware` (the driver chain and `QueryTracker` are concurrent): `go test -race ./middleware/`.

## Module topology

Nine Go modules, all on **Go 1.27**, kept in lockstep:

- root (`github.com/KARTIKrocks/sqlguard`) — core analyzer, middleware, reporter, `config`, CLI. Near-zero-dependency: `analyzer`/`middleware`/`reporter` stay dependency-free; the only third-party deps are `gopkg.in/yaml.v3` (isolated to the `config` package) and the CLI's own — cobra, `x/tools` (scanner), sqlite3 (tests), and the `pgx/v5/stdlib` + `go-sql-driver/mysql` drivers that `cmd/sqlguard/db.go` blank-imports so `sqlguard explain` can connect. Go compiles per imported package, so a library consumer of `analyzer`/`middleware` links none of the CLI's deps. Importing `analyzer`/`middleware` does not pull YAML.
- `parsers/pgparser`, `parsers/mysqlparser` — opt-in real SQL grammars, isolated in their own modules so the heavy parser deps never enter a consumer's build unless explicitly imported.
- `integrations/gormguard`, `integrations/sqlxguard`, `integrations/pgxguard`, `integrations/bunguard`, `integrations/xormguard`, `integrations/entguard` — ORM/driver adapters, also separate so their deps stay opt-in. **Every integration is now built on the exported `middleware.Guard` core**, so all inherit redaction-by-default, stable fingerprints, the parser seam, slow-query and N+1 with no parallel option surface. `pgxguard` covers native pgx/pgxpool (which bypasses `database/sql`) via pgx's tracer seam; `gormguard`/`bunguard`/`xormguard` hook each ORM's native before/after callback seam (`gorm.Plugin`, `bun.QueryHook`, xorm `contexts.Hook`); `entguard` decorates ent's `dialect.Driver` (Exec/Query + transactions). `gormguard`/`sqlxguard` were migrated to the shared core in roadmap item 11.1.

When changing the public API or Go version, update all nine `go.mod` files and `.github/workflows/ci.yml` together.

## Architecture

**Runtime interception is at the `database/sql` driver layer, not a wrapper type.** `middleware/driver.go` hand-implements the standard sqlmw/instrumentedsql/otelsql chain (`Driver`+`DriverContext` → `Connector` → `Conn` → `Stmt`/`Tx`) with zero dependencies. Consumers get a real `*sql.DB` back via `sqlguard.Register(name, baseDriver, opts...)` (then `sql.Open`) or `sqlguard.OpenDB(connector, opts...)`. Key invariant: optional driver interfaces (`QueryerContext`, `Pinger`, `SessionResetter`, `NamedValueChecker`, …) are _structurally_ implemented on every wrapper type, but each method forwards to the base only if the base implements that interface, otherwise returns `driver.ErrSkip` / a documented no-op so `database/sql` falls back exactly as it would for the bare driver. Do not "simplify" these away — they preserve base-driver behavior. The deprecated-path delegations (`base.Begin`, legacy `Queryer`/`Execer`, `Stmt.Exec/Query`) are deliberate and `//nolint:staticcheck`-annotated; a faithful wrapper must delegate to whatever the wrapped driver exposes.

**A query must be analyzed exactly once per execution, so every interception point in `driver.go` analyzes _after_ calling the base, never before** (`analyzeExecuted`). Whether the base ran the query is knowable only from its answer, and two answers mean it did not — after each, `database/sql` re-issues the same logical query and it re-enters the chain. `driver.ErrSkip` is a per-call answer, not only a per-driver one: a base that implements `QueryerContext` may still decline an individual query, and the Prepare+Query fallback then analyzes it at `wStmt`; this is the common path, not an edge case, since `go-sql-driver/mysql` returns `ErrSkip` for every parameterized query unless `interpolateParams=true`. `driver.ErrBadConn` means the connection was already dead — its contract forbids returning it when the operation may have run — and `database/sql` retries the whole query up to twice more, at both the conn and the stmt level. Analyzing a declined attempt multiplies one logical query by two or three; the duplicate static finding hides behind the dedup window, but the inflated N+1 count does not and silently lowers every configured threshold (#67). Argument conversion (`namedToValues`) therefore also runs _before_ analysis: a call it rejects never reaches the base. `Guard.Observe` (check-then-time) stays for interception points that are only told a query ran, which is every out-of-tree integration (`pgxguard`'s tracer hooks, …); nothing in `driver.go` is in that position. Pinned by the `fakeErrSkipDriver` / `fakeBadConnDriver` tests in `middleware/driver_fallback_test.go`.

**`middleware/guard.go`** is the single analysis core, exported as `middleware.Guard` with `Check` / `CheckLatency` / `Observe` (start-end split, returns a latency closure designed for ctx-stashed tracer hooks like pgx) / `ResetN1` / `Analyzer`. Every interception point in the driver chain (`driver.go`) calls into one `Guard`, and **every out-of-tree integration must too** — `integrations/pgxguard` is the reference example. Hand-rolling `check`/`checkLatency` (the old `sqlxguard`/`gormguard` pattern) silently loses redaction-by-default, fingerprints, the parser seam, config, and N+1; do not copy that shape for new integrations.

**The analyzer is parser-pluggable.** `analyzer.Analyzer` runs `Rule`s against a normalized, dialect-agnostic `Statement` produced by an `analyzer.Parser` (`analyzer/parser.go`, `statement.go`). The default `FallbackParser` (`fallback.go`) is zero-dependency, strips comments/string literals, and never errors. `analyzer.Analyze` degrades to the FallbackParser if a configured parser errors, so analysis never breaks the caller's query path. Real grammars are supplied via `middleware.WithParser(...)` / `analyzer.Default().WithParser(...)` using the `parsers/*` modules. Rules read the `Statement`, never raw SQL.

**A dialect parser may only remove findings, never add one.** Opting into a real grammar is sold as trading false positives away; a grammar-only finding inverts that, and the reporting surface is identical, so nothing warns. `TestParser_NeverAddsFindingTheFallbackDoesNot` in each `parsers/*` module runs a corpus through both the grammar and the FallbackParser and fails on any rule the grammar reports and the fallback does not. It is an invariant over a corpus, not a proof: the shape that breaks it is a statement the grammar understands and the fallback's keyword list does not, which is exactly how every instance in #68 arose (`INSERT ... DEFAULT VALUES` and `UPSERT`, plain and CTE-prefixed, under `pgparser`; `REPLACE` and the `INTO`-less `INSERT t VALUES (...)` under `mysqlparser`). So **when a parser learns a statement kind, the fallback has to learn it too** — `detectKind` and `insertColumnsListed` are the pair to check — and a new structural field read by a rule needs a corpus row here. `detectKind` recognizes the insert-like keywords in two places, leading and after a `WITH` clause, and both require a table name after the keyword so a `REPLACE(str, from, to)` call is never read as the statement. `insertColumnsListed` anchors on the **statement head** whenever it starts the statement and falls back to the `INTO` clause only for the CTE-prefixed forms, where the keyword sits mid-statement and can also occur inside the CTE body. That order matters: searching for `INTO` first matches an identifier named `into` in the column list of a form that omits the keyword, reads the list as the target table, and reports a statement that does name its columns. Because the test compares a satellite module against the core's fallback, a corpus row depending on core support the published core lacks is skipped rather than failed, so `GOWORK=off` stays green between lockstep tags. The converse holds too: **a dialect parser resets the structural fields only inside a `case` for an AST node it models, and any other node returns the fallback's `Statement` untouched with `Exact = false`.** Blanking them up front dropped every finding on `CREATE VIEW v AS SELECT * FROM t`, `EXPLAIN SELECT *` and the like (#81), because nothing had been derived to replace them — a false negative the "never adds" test cannot see, so `TestParser_KeepsFallbackFactsForUnmodelledStatements` pins it. A field refilled from the AST must mean what its name says: `HasLimit` is a row count, not the presence of a limit node, which pgparser also builds for a bare `OFFSET` (#82). `HasWhere`/`HasLimit` count a clause only where it bounds the statement's rows: the top level, and for a `SELECT` a derived table, CTE body or parenthesised set-operation operand (`scopedBounds`, which counts a keyword only where every enclosing parenthesis is a row source, so a scalar subquery nested inside a derived table does not count either), never `IN (...)`, a scalar subquery or a function argument. The parsers OR their top-level AST answer with the fallback's (`keepFallbackBounds`) for every `SELECT`, so the two agree by construction (#91).

**Rules self-register; config is resolved once, never per query.** Built-in rules call `analyzer.Register(RuleSpec{...})` from `init()` in `analyzer/rules.go` — a stable name, default severity, and a settings-aware `Factory`. To add a rule, write it and add one `Register` call; **do not** hand-maintain a rule list in `Default()`. Being addressable by name is what makes enable/disable, severity overrides, per-rule `Settings`, and suppressions work uniformly. `analyzer.Profile` (disabled set, `only` whitelist, severity map, per-rule settings) is applied in `DefaultWithProfile` at construction; the per-query `Analyze` path does no config work (it runs on every query through the driver — keep it allocation-light). `analyzer` must stay free of `config`/YAML imports.

**Not every registered rule is evaluated by the Analyzer.** A `RuleSpec` with a nil `Factory` registers a name without a rule body — `RuleSpec.Evaluated()` reports the difference, and `DefaultWithProfile` skips those when binding. Seven use this: `slow-query` and `n-plus-one`, which `middleware` derives from latency and fingerprint counts, and `seq-scan` / `high-cost` / `full-table-scan` / `no-index-used` / `filesort`, which `explain` derives from the database's own plan. None can be run against a parsed `Statement`, but all seven are documented as rules, so they register to be **addressable**: `disable`, `only`, `severity` and `settings` must mean the same thing on every surface. Their owners ask `Analyzer.RuleEnabled` / `RuleSeverity` / `RuleSettings` for the resolved decision. **`RuleEnabled` answers `disable:` and `severity: off` but deliberately ignores the `only:` whitelist**, because `only:` selects which rules are evaluated _against a statement_ and none of these seven are: a list written to focus `sqlguard scan` would otherwise switch off latency and N+1 reporting in a running application and blank out `sqlguard explain`, none of which it names, and none of which warns. Switching one off takes naming it, which is why `disable:` reaches every surface and `only:` reaches one (pinned by `TestRuleEnabledIgnoresOnly`, `TestRuleEnabledHonoursDisableInsideAnOnlyList` and `TestApplyProfile_IgnoresOnly`). `Guard` resolves its two once in `NewGuard` (the per-query path stays config-free), and `explain` filters centrally in `applyProfile` rather than at each of the five sites that build a finding, so a plan rule added later cannot forget the check. All seven are registered in `analyzer/rules.go`, **not** in the packages that own them: `config` validates names against `analyzer.RuleNames()` while importing only `analyzer`, so registering `seq-scan` from `explain`'s `init()` would make a config naming it fail for anyone who doesn't link that package. Per-rule tunables live in `rules.settings` for these too (`slow-query.threshold`, `n-plus-one.threshold`/`window`, the latter pair also being what turns N+1 on from a file); an explicit Go option (`WithSlowQueryThreshold`, `WithN1Detection`) outranks the file. `config.checkSettings` validates the whole settings block, because every read path — `Settings.Duration`, `Settings.Int` — falls back to the caller's default rather than failing, so anything it cannot use becomes a silently wrong threshold (or, for `n-plus-one`, detection that never switches on). It checks the key against `ruleSettings`, which is the complete tunable set by design: a key absent from a listed rule is a misspelling, and any key on an unlisted rule is a mistake, since that rule reads no settings. It also checks the value's type, rejects a non-positive `n-plus-one.threshold`, and reports half a paired block. `config.checkScanHasRules` covers the shapes that only became expressible once the seven were registered, and asks `Profile.Skip` — the same question `DefaultWithProfile` asks — rather than testing the list against `EvaluatedRuleNames()`, which was blind to a name `only:` selects and `disable:` or `severity: off` then takes away again. It is gated on `only:` being configured, because disabling every rule without one is a legitimate runtime-only setup. Validation reads values through `Settings.LookupDuration`/`LookupInt`, the accessors `Duration`/`Int` themselves delegate to, so a value the loader accepts can never be one the reader silently replaces with a default.

**`config` is the only YAML-aware package.** It loads `.sqlguard.yml` (`Load`/`Discover` walks up to the git root), translates it to an `analyzer.Profile`, and exposes `MiddlewareOptions()`/`Middleware()` helpers. It depends on `analyzer` (and `middleware` for the helper); nothing depends on `config`. This keeps `gopkg.in/yaml.v3` out of the `analyzer`/`middleware` import graph for library users who don't opt into file config. Parsing is lenient by default (unknown keys/rules warn); `strict: true` makes them fatal — so a newer config still loads on an older binary.

**Suppression has two layers** (`analyzer/suppress.go`): in-SQL `-- sqlguard:ignore` / `/* sqlguard:ignore:rule-a,rule-b */` / `# sqlguard:ignore`, honored at runtime _and_ statically; and Go-source `// sqlguard:ignore[:rules]` via `ParseIgnoreComment`. **An in-SQL directive counts only inside a comment span, never inside a literal.** `parseIgnoreDirective` lexes the SQL and matches the marker-less `ignoreTokenRe` only against comment text. A regex anchored on a preceding comment marker is not enough — the marker can itself sit inside a string, so `'-- sqlguard:ignore'` in a user-supplied value switched every rule off (#66). Where a comment starts depends on where each literal ends, so it uses the server readings below (`markSQL`) and takes the strictest side: a directive counts only where some reading puts it in a comment and **no** reading puts it in quotes. A spurious suppression hides findings; a missed one only reports a finding, so ambiguity resolves to not suppressing. Comment markers vary as well — `#` is XOR in Postgres and MySQL's `--` needs trailing whitespace — so a comment in any one dialect is enough (a genuine `# sqlguard:ignore` counts); do not require every reading to agree that it is one. `//` is not a SQL comment and is not honored in SQL. `ParseIgnoreComment` shares `ignoreTokenRe` because go/ast has already stripped the `//`, so its input is comment text by construction. The scanner (`cmd/sqlguard/scan.go`) applies it against the AST comment map for the call line and the line directly above. Pinned by `TestParseIgnoreDirective`.

**All entry surfaces share the analyzer/reporter.** In-repo: the runtime `database/sql` driver chain (above), the CLI static scanner (`cmd/sqlguard/scan.go`), and the EXPLAIN-plan analyzer (`explain/`). Out-of-tree integrations are additional runtime entry surfaces and go through the same exported `middleware.Guard` (`pgxguard` hooks `pgx.QueryTracer`/`BatchTracer` for native pgx/pgxpool, which never touches `database/sql`). Findings are `analyzer.Result`s emitted through a `reporter.Reporter` (default `reporter.ConsoleReporter`).

**Redaction is the default, and there is one canonical normalizer.** `analyzer/redact.go` holds `Redact` (string + numeric literals → `?`, comments stripped, identifiers/structure preserved — reads the query through `markSQL`, never errors) and `Fingerprint` (`Redact` + whitespace-collapse + `(?, ?, ?)`→`(?)` list-fold). `Redact` covers single-quoted literals (doubled-quote **and** backslash escapes), Postgres dollar-quoted strings (`$$…$$` / `$tag$…$tag$`, non-ASCII tags included), and decimal/hex/binary/exponent numerics. A double-quoted run is a literal under a MySQL dialect and an identifier under Postgres; with the dialect unknown it is kept only when identifier-shaped, so any identifier-shaped value (`"alice"`, `"sk_live_51Habc"`) is the remaining gap (#62). `Result.Query` is redacted **before any Result leaves the process** so literals never reach a log sink; `Result.Fingerprint` is **always** set (PII-free, low-cardinality, safe as a metric label). Policy lives on the `Analyzer` (`rawQuery` field, default redact; `WithRawQuery()` opt-out; `Profile.RawQuery` / config `redact: false`); `Analyze` sets `Query`/`Fingerprint` on every result centrally, a slow-query finding (`guard.go`) goes through `Analyzer.PrepareQuery`, and an n+1 finding reports a pattern, so its `Query` is the guard's `Analyzer.Fingerprint`, redacted by construction. **Do not add a second normalizer** — the N+1 group key _is_ the guard's `Analyzer.Fingerprint`, which `NewQueryTracker` takes as its first argument. `explain` keeps `Query` raw (the user typed it on their own CLI) but still sets `Fingerprint`, read in the connected database's dialect.

**`Redact`, `IsMultiStatement` and the ignore directive read SQL through one set of server readings, and none of them may pick a single reading.** Servers disagree about where a string or a comment ends, and one wrong guess turns the rest of the query inside out: a value reads as structure and structure as a value. `serverReadings` (`analyzer/multistatement.go`) lists each way a real server can read a query (Postgres with `standard_conforming_strings` on and off; MySQL/MariaDB by default, under `ANSI_QUOTES` and under `NO_BACKSLASH_ESCAPES`, each with and without `$$` strings; and SQLite, for an unknown dialect only), and every caller scans the raw text once per reading, then takes its own safe side. `Redact` must never leave a literal byte in its output, so it redacts a byte that is in a literal under **any** reading (`markSQL`, `analyzer/marks.go`). `IsMultiStatement` must never miss a `;`, so it refuses when **any** reading finds one with SQL after it. `parseIgnoreDirective` must never honor text in a value, so a directive counts only where **no** reading puts it in quotes. `markSQL` runs on the per-query path, so it skips readings that cannot differ on the query at hand (`features.simplify`); `FuzzRedact` checks that the shortcut never loses a mark. A reading fixes every lexical rule together — backslashes, `$$`, backtick and `[bracketed]` names, `#` and `--` comments, comment nesting, line ends — because a quote read too long anywhere hides what follows it: varying one rule at a time is what let `SELECT '\''; DROP TABLE t` through and what leaked the last value of `E'\'' … 'x\' … 'secret'`, where one Postgres query mixes both backslash rules. An executable comment (`/*! … */`) depends on the server version: any `;` after one is refused, and `markSQL` reads it as a comment, as a skipped comment and as SQL, redacting the rest when several could differ (`mixedExecutables`). A number is kept only where **every** reading puts it in a quoted name, and a comment that only some readings leave open does not strip the text after it. **Do not drop a reading because it leaves a string unclosed**: a server using it rejects the query, but a rejected query is still analyzed, so its values would leak. The cost is that `$$it's$$` or `--don't` merges fingerprints when the dialect is unknown. A reading also depends on the connection's character set — in GBK, Big5 and Shift JIS ASCII punctuation from `0x40` up, such as a backslash or a backtick, can be the second half of a character, on Postgres as well as MySQL, and in latin1 MySQL reads the byte `0xA0` as a space, so `--\xA0` opens a comment — so a query with a `;` and such bytes is refused too (`charsetDependent`), and `markSQL` adds a reading for each of those character sets (`charsetVariants`) rather than redacting the rest, because such bytes are common in UTF-8 text. Collapsing any of them to a single reading is a literal leak or an EXPLAIN separator bypass — both happened during development and are pinned by `TestRedactNoLeakAcrossDialectAmbiguity` and `TestIsMultiStatementNeedsEveryReading`; `test/integration/separator_test.go` checks the refusal against live servers that do run the second statement, and `test/integration/redact_test.go` that a value a live server returns never survives redaction. Over-redaction also changes the fingerprint, so an ambiguous query groups separately for N+1/dedup; that is the accepted cost.

**The dialect hint may only narrow a hedge, never widen a leak.** `analyzer.Dialect` (unknown, Postgres, MySQL) tells the lexer above which dialect it is reading, so it can stop hedging where the dialect settles the question: MySQL's `"..."` literals (#62), the backslash union that splits fingerprints (#64), and the `$$` reading `explain` refuses on (#65). It is resolved once at construction, never per query, with fixed precedence: `middleware.WithDialect`, then the Analyzer's own (config `dialect:`, then a single-dialect parser, which the dialect follows unless one was set explicitly), then `WithDetectedDialect`, which integrations pass and `WrapDriver`/`WrapConnector` derive from the base driver's package path. `DialectUnknown` is what every wrapped or unlisted driver gets, so it must stay the hedging, dialect-agnostic reading. A known dialect may drop a hedge only where that dialect makes the answer certain: it must never let `Redact` keep a byte that a server of that dialect can read as a literal, nor let `IsMultiStatement` miss a `;` that such a server would act on. (A known dialect drops only the other dialect's readings. That is safe for `explain` even if the dialect is declared wrongly: the `EXPLAIN` prefix is then a syntax error and nothing runs.) (Postgres keeping a `"Order Details"` the unknown scan redacts is not a leak: there `"…"` is never a literal.) Server settings still vary quoting inside a dialect — MySQL `ANSI_QUOTES`, Postgres `standard_conforming_strings=off` — so a dialect-specific reading must be safe under those too, or be opt-in. Pinned by `TestGuardDialectPrecedence`, `TestAnalyzerDialect`, `TestRedactDoubleQuotesByDialect`, `TestN1GroupsByTheGuardsDialect` and `FuzzRedact`, which checks that every reading of each dialect is honored; `TestN1GroupsByTheGuardsDialect` guards that the N+1 key is the guard's analyzer fingerprint, not the dialect-blind package `Fingerprint`.

**`explain` is hostile-input-validated, never executes.** `explain.validate` rejects empty input, uses `Analyzer.IsMultiStatement` in the connected dialect (comment/string-literal-aware — a `;` in a `--`/`/* */`/string can't smuggle a second statement) instead of `strings.Contains(query, ";")`, and classifies via the FallbackParser: `SELECT`/`WITH` only by default, DML behind `explain.WithAllowDML()` (CLI `--allow-dml`), everything else refused. Every EXPLAIN runs in a `BeginTx` + deferred `Rollback` and never uses `ANALYZE`, so it is plan-only and cannot commit. The tx is `ReadOnly:true` everywhere **except** MySQL/MariaDB under `--allow-dml`, which reject every statement inside a read-only tx (error 1792) — that path is `ReadOnly:false`, so the rollback is the only thing standing between a smuggled statement and a commit, and MySQL implicit-commits DDL past it. That is why `IsMultiStatement` fails closed. EXPLAIN takes no bind params, so concatenation is unavoidable by design — the defense is `validate` + the always-rolled-back tx, not parameterization; keep both.

## Documentation website

The docs site lives on `main` in **`website/`** and is built with **Docusaurus**
(TypeScript, Biome for lint/format). It is published to GitHub Pages by
`.github/workflows/docs.yml` on every push to `main` that touches `website/` —
there is no manual deploy step and nothing to mirror onto another branch.

```bash
cd website
npm ci
npm start          # preview at localhost:3000/sqlguard/
npm run check      # lint + typecheck + build — what the Docs workflow runs
```

`npm run lint` is `biome check`, which covers formatting as well as linting.
Biome has no Markdown support, so prose is linted separately and repo-wide with
`make lint-docs` (config: `.markdownlint-cli2.jsonc`); that job runs in `ci.yml`,
not `docs.yml`, because `docs.yml` is path-filtered to `website/**` and would
never see a README change.

**The `overrides` block in `website/package.json` is a security pin, not a
preference.** `js-yaml` and `serialize-javascript` reach the build only through
Docusaurus, which pins versions with open advisories against them; the override
forces the patched releases. `npm audit fix` cannot do this on its own — it
proposes downgrading `@docusaurus/core` instead, which is worse. Drop an entry
once Docusaurus ships a release that already resolves past it, and re-run
`npm run check` after touching the block, since a transitive pin is exactly the
kind of change that breaks the build rather than the lint. Advisories that
remain are `webpack-dev-server`'s, which `npm start` uses and neither `ci.yml`
nor `docs.yml` ever runs.

**Versioning is by snapshot, not per release.** `website/docs/` is the
unreleased/current documentation (served at `/docs/next/`);
`website/versioned_docs/version-0.2/` is a frozen snapshot of what a released
version does (served at `/docs/`). Versions are `MAJOR.MINOR`.

- **Never edit `website/versioned_docs/`.** Changing a snapshot rewrites history
  for users still on that version. Snapshots are cut deliberately with
  `npm run cut-version -- X.Y` (`website/scripts/cut-version.mjs`); see
  `website/VERSIONING.md` for when a release earns one.
- **Public API change** — update the matching page under `website/docs/` and mark
  the version inline rather than cutting a new snapshot: append `_0.3+_` to an
  API table cell, open a paragraph with `_Added in 0.3._`, add a trailing
  `// 0.3+` comment in a code block, or write `_Changed in 0.3._` plus one line
  on the previous behaviour.
- **Names must be exact.** Every name the docs present as sqlguard's own — an
  option, function, type or rule — must match an exported identifier or
  registered rule name; check the source before writing one. This is about
  sqlguard's API: a third-party identifier the docs name (`sql.Open`,
  `stdlib.GetConnector`, `gorm.Plugin`, `interpolateParams`,
  `standard_conforming_strings`) is correct when it matches upstream.
- **Blog** is wired up but has no posts, so the navbar/footer carry no Blog
  link; add the links in `docusaurus.config.ts` together with the first post.

Internal links are checked at build time (`onBrokenLinks: 'throw'`), so a
renamed page fails the Docs workflow rather than shipping a dead link. External
links are **not** checked. `website/docs/intro.md` has `slug: /`, so its links
must be file-relative (`./middleware.md`), not id-relative.

## Conventions

- **Pre-release, no backward compatibility.** Nothing is shipped. Prefer the clean design over preserving existing public APIs; do not add deprecation shims or compat layers. When a better design presents itself, replace rather than add-alongside.
- Modern Go idioms expected (range-over-int, compile-time interface-satisfaction asserts `var _ I = (*T)(nil)`, `any`).
- Lint config specifics: `revive`'s `exported` rule is **enabled** — exported symbols need a doc comment (starting with the symbol name), and type names must not stutter with their package (e.g. `explain.Result`, not `explain.ExplainResult`); `gocyclo` min-complexity is 15; `errcheck` is relaxed in `_test.go`.

## AI reviewer configuration

Four reviewers are configured from files in this repo, and they are kept in
sync by hand:

- `.coderabbit.yaml` — CodeRabbit: `path_filters`, per-path `path_instructions`,
  and the linters it re-runs (golangci-lint, gitleaks, actionlint, markdownlint,
  biome).
- `.greptile/` — Greptile: `config.json` (scoped rules with ids and severities,
  ignore patterns), `files.json` (the files it should read for context), and
  `rules.md` (prose rationale with worked examples from real bugs).
- `.codeant/` — CodeAnt AI: `review.json` (rules), `instructions.json`
  (context that prevents false positives), `configuration.json` (which
  analyses run, and over which files) and `quality_gates_conditions.json`.
  `.codeant/README.md` documents each choice.
- This file, which every coding agent reads.

**An invariant documented here belongs in all of them.** Each config is the
same knowledge aimed at a different reviewer, so a new invariant — or a
correction to one — is only half-landed if it lives in one file. Rule ids are
deliberately shared across `.greptile/config.json` and `.codeant/review.json`
(`redaction-default`, `explain-never-executes`, `analyze-once-per-execution`,
…) so one invariant has one name wherever it is reported. The same applies in
reverse: a rule that turns out to be wrong is wrong in three places.

Prefer a rule that states the invariant and its reason over one that restates
a lint. `make ci` already gates gofmt, `go vet`, golangci-lint, govulncheck,
`go test -race` and markdownlint across all nine modules, and a separate
workflow runs CodeQL; review budget is better spent on the cross-module and
design reasoning those tools cannot do.
