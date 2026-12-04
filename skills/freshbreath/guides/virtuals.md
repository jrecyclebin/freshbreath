# Writing Tool Scripts for Virtual Services

Virtual services are simply wrappers around API calls (or any kind of HTTP
request) into a set of tools that can be used as an MCP or from the ServiceProxy
`callTool` function. These tool scripts are a custom text format that describes
a series of HTTP requests, followed by a response: usually a JSON object. They
can also wrap SQL queries against a database — see the SQL Steps section
below.

Let's dig into a quick example for a Github tool script:

```
[create-pull-request] Open a new pull request in a repository.

POST https://api.github.com/repos/$owner/$repo/pulls
Authorization: Bearer $token
Content-Type: application/json
{
  "title": $title,
  "body": $body,
  "head": $head,
  "base": $base
}

HTTP 201
---
[list-pull-requests] List pull requests for a repository, optionally filtered by state.
# $state is one of: open, closed, all (default: open)

GET https://api.github.com/repos/$owner/$repo/pulls?state=$state&per_page=50
Authorization: Bearer $token

HTTP 200
```

This script describes two tools: `create-pull-request` and `list-pull-requests`.
Each tool is separated by a line containing three dashes (`---`). The first line
of each tool script contains the name of the tool and a brief description. The
rest of the tool script is a series of HTTP requests, followed by the expected
response.

A virtual service tool script has this basic structure:

- Tool header: `[tool-name] Tool description here.`
- HTTP request: The HTTP method, URL, headers, and body (if applicable) along
  with an expected HTTP response status code (usually "HTTP 200")..
- (Optional) Additional requests: each starting with the HTTP method and URL,
  followed by headers, body and status code.
- Final response shaping: an optional response body to return from the tool.

If no response body is specified, the final request's response body will be
returned as-is. So, in the `list-pull-requests` tool above, the response body
from Github will be returned as-is.

Aside from the request and response layouts, tool scripts can also include:

- Comments: Lines starting with `#` are comments and are ignored by the parser
  — except comments directly under the `[tool-name]` header, which continue
  the tool's description (joined with spaces) until the first blank or
  non-comment line. Use them to wrap a long description.
- Type annotations: Lines starting with `$arg is type` indicate that the argument
  is expected to be of a certain type (string, object, number, boolean, array,
  encrypted, or path — a string that substitutes whole into a URL path)
  and whether it is optional with a question mark (`number?`).
- Assignments: Lines starting with `$var = <jq>` assign a jq expression's
  result to a `$var` (visible to the rest of the tool). The expression is jq:
  `.displayName`, `.rows | map(.id)`, `url($url).host`, `42`, `"literal"`.
- Assertions: A bare `assert(<jq cond>; "message")` checks a condition and
  fails the tool with a 400 if it's false (jq-falsy — only `false` and `null`
  fail). It returns its input unchanged on success, so it composes in a
  pipeline: `.nextLink | url(.).host | assert(. == "graph.microsoft.com"; "bad host")`.

These additions affect the HTTP requests that they precede, and can be used to
modify the request or response.

**Spanning lines.** Any line can be continued onto the lines beneath it by
indenting them. The continuation ends at the first non-indented line; blank
lines and indented `#` comments in between are skipped.

- A request URL joins its continuations with nothing in between (URLs hold
  no spaces): `GET https://api.example.com/search` then `  ?q=$q` then
  `  &limit=$limit`.
- A header value joins its continuations with spaces.
- Assignments, assertions, request bodies and shaping blocks are jq: they
  span lines either by indenting or by leaving a bracket open.
- A type annotation joins with spaces, so an enum can list one value per
  line (`$state is "open"` then `  | "closed"` then `  | "all"`).
- SQL steps work the same way (see SQL Steps below).

So never indent a line you mean to stand on its own: an indented `GET` under
an assignment becomes part of that assignment.

## Calling Convention

Generally speaking, arguments to the tools for a virtual service are inferred
from the `$`-prefixed variables throughout the tool script. It is assumed that
these variables will be strings - and all are required arguments. Fresh Breath
simply takes stocks of all variables used and expects them to be passed in as
arguments to the tool.

The Fresh Breath `callTool` method (available for ServiceProxy objects) can be
used to call a tool in a virtual service. The first argument is the name of the
tool to call, and the second argument is a dictionary of arguments to pass to
the tool.

So, to call `list-pull-requests` above:

```
const prs = await githubService.callTool('list-pull-requests', {
  owner: 'octocat',
  repo: 'Hello-World',
  state: 'open'
});
```

The `$token` variable is a special case: Fresh Breath fills it in with the
credential that should go upstream, and *which* credential that is depends on
the service's **acts as** slot:

* **A stored record** (api_key, ssh_key) — that credential, the same for every
  caller. This is the one that works with nobody present.
* **An interactive record** (oidc, oauth2) — the caller's own credential for
  that provider, unsealed from their Fresh Breath token. The caller has to have
  logged in to that record.
* **Empty** — the caller's own credential, whatever their gate yielded. Behind
  an open gate the caller's `Authorization` simply rides through untouched;
  behind a passphrase gate it is the caller's Fresh Breath session itself.

**Calling Fresh Breath itself.** Write a step's URL as a path — `GET /api/me`
— and it resolves against Fresh Breath's own address. Fresh Breath's API takes
Fresh Breath tokens, so a tool whose *every* HTTP step is a relative path (and
that has no URL elicitation) gets the caller's Fresh Breath token as `$token`,
whatever the gate — passphrase or SSO. Any other tool gets the upstream
credential described above, and never a Fresh Breath token: behind an SSO gate
that is the provider's token (Microsoft's, say, for Graph); behind a
passphrase gate there is none, so `$token` is undefined and a step using it
fails. Since an assignment could carry `$token` from a relative step to an
absolute one, the choice is made for the whole tool, not per step — split a
tool that needs both into two.

The HTTP proxy follows the same rule: a service with a relative URL gets the
caller's Fresh Breath token, and a service elsewhere never does (not even
passed through an open gate).

(Technically the browser holds a Fresh Breath token with upstream credentials
sealed inside it, unreadable there; the server unseals the right one on the way
out. The same resolution feeds the HTTP proxy, so the two can't drift.)

**Unattended callers.** A Scheduled Task, or anything else running with nobody
in front of it, has no interactive credential to offer. If a tool needs to reach
upstream unattended, its service must **act as a stored record** — an api_key or
ssh_key. An interactive record fails the call rather than silently sending
nothing, and the error says which record needs the login.

A few other variables that come with token:

* `$token_email`: the user's email address.
* `$token_id`: the user's numeric ID in Fresh Breath.
* `$token_sub`: the user's 'sub' claim.

If a tool uses any of these, the caller must be logged in - the call fails
otherwise. (`$token_id` is the one exception in spirit: a logged-in user
without a Fresh Breath account gets `null` - see the SQL section below.)

There are some additional ways to format JSON requests in tool scripts, which
can be seen in the example below for a SharePoint virtual service:

```
[get-site] Resolve a SharePoint site URL to a site ID.

$site = url($url)
$hostname = $site.host
$pathname = $site.path
GET https://graph.microsoft.com/v1.0/sites/$hostname:$pathname
Authorization: Bearer $token

HTTP 200
---
[add-list-item] Add a new item to a list.
# Adjust the fields object to match your list's actual columns.

$fields is object
POST https://graph.microsoft.com/v1.0/sites/$site_id/lists/$list_id/items
Authorization: Bearer $token
Content-Type: application/json
{
  "fields": $fields
}

HTTP 201
---
[get-list-next] Fetch the next page of items using the @odata.nextLink from a previous response.

assert(url($next_link).host == "graph.microsoft.com"; "Invalid nextLink")
GET $next_link
Authorization: Bearer $token

HTTP 200
---
[update-list-item] Update fields on an existing item.
# Adjust the body to match the columns you want to update.

PATCH https://graph.microsoft.com/v1.0/sites/$site_id/lists/$list_id/items/$item_id/fields
Authorization: Bearer $token
Content-Type: application/json
$fields

HTTP 200
```

First off, notice the use of the `url` function. It's a jq function
(registered by Fresh Breath) that parses a URL into an object — usable
anywhere a jq expression is, including the `assert(...; ...)` check in
`get-list-next`. The object carries `scheme`, `host` (the authority —
hostname plus `:port` when one is present), `hostname` and `port` split
out, `path`, `query` (the raw query string, not a parsed object) and
`fragment`, plus `user` and `password` when the URL carries userinfo.
`get-site` assigns it once (`$site = url($url)`) and reads the parts off
it (`$site.host`, `$site.path`) — they become separate strings again
because a URL line interpolates whole `$vars` only, so the `GET` line
splices `$hostname` and `$pathname`. Those custom variables can also be
used in the response — like arguments can.

Variables that are *assigned* in the tool script are not treated as arguments - so
those names will be eliminated from the tool's argument list.

Both tools build a request body. `add-list-item`'s body is `$fields` — the
object goes on the wire as JSON. `update-list-item`'s body is also just
`$fields` (it sends the whole fields object); to merge a fields object with
extra keys, use jq's `+`: `$fields + {title: $new}`. See Request Bodies below.

Possible types for tool arguments are: 'string', 'object', 'number', 'boolean',
'array', 'encrypted' (see Encrypted Parameters below), and 'path'. The default
type is 'string' if no type is specified.

**'path' matters in URL templates**: a substituted value is percent-escaped as
a *single path segment* — its slashes, `?`s and spaces become `%2F`, `%3F`,
`%20` — so one variable can never walk out of its spot in the URL or smuggle
a query in. A variable declared `is path` carries whole segments instead
(slashes are structure, not content) and substitutes raw. The classic case is
a device-flow hand-off reading a whole URL from the response:

```
$verification_url is path
URL $verification_url "Visit to authorize"
```

Query-string values are always escaped (`is path` changes nothing there —
paths are the only whole-value position), and headers are never escaped.

Non-string values become text before escaping: numbers print plainly
(`1000000`, never `1e+06`), objects as JSON, and arrays comma-joined —
`?ids=$ids` with `[1, 2, 3]` sends `ids=1,2,3`, the shape most REST APIs
expect. If an API wants a JSON array instead, build it first:
`$ids_json = ($ids | tojson)`.

If multiple variables share a type, they can also share a definition:

```
$offset, $count is number?
```

This declares two optional numerical arguments for the tool.

You can also define enums - a limited selection of possible strings that work
for that variable.

```
$status is "todo" | "active" | "completed" | "aborted"
```

These are still strings - a string is expected as input. But the tool will
give back an error if the string doesn't match. For MCPs, this list shows up
in the tool definition so a caller will know what to pass in.

## Object Traversal and jq

The workhorse of a virtual service is [jq](https://jqlang.github.io/jq/manual/).
Reading the response, reshaping it, building a request body, running an
assertion, redacting a field — these are all jq expressions. A few Fresh
Breath additions (`url`, `assert`, `decrypt`) are registered as
jq functions so they compose in pipelines like any builtin.

In a jq expression, `.` is **the response the step just got** (or the SQL
result, or the form answers), and `$name` is a **$-variable**: a caller
argument, a value an earlier step assigned with `$name = expr`, or one of
the `$token*` identity built-ins. They live in separate namespaces — a
response can even have a field named `site_id` alongside a `$site_id`
variable, and neither shadows the other — but you traverse and combine
them with the same jq operators: `$projects | map(.name)`, `$projects[0].id`,
`.rows + {caller: $token_email}`.

For example, given this response:

```
{
  "data": {
    "items": [
      { "id": 1, "name": "Item 1" },
      { "id": 2, "name": "Item 2" }
    ]
  }
}
```

`.data.items` is the array; `.data.items[]` fans the elements out;
`.data.items | map(.name)` is `["Item 1", "Item 2"]`; `[.data.items[] | select(.id > 1)]`
is `[{"id":2,"name":"Item 2"}]`. jq's full query syntax — `#(...)` filters,
`...` recurses, `@base64` formats, `|` pipes — is available everywhere a jq
expression is. (One Fresh Breath limit: each expression produces a single
result, so use `[... ]` to collect a stream rather than `... | ...` bare.)

## Request Bodies

The request body is a jq expression. Its result is what goes on the wire:
a **string** result is sent verbatim as raw bytes (with a `Content-Type` you
must set yourself — no default, and missing it is an error), and anything
else is JSON-encoded and sent as `application/json` when you didn't set one.

```
[upload-file] Upload a file's contents to a path.

PUT https://api.example.com/files/$path
Authorization: Bearer $token
Content-Type: text/plain
$content

HTTP 200
```

Here the body is just `$content`, a string, so its bytes go through
unchanged. Need to transform it first? Make the body an expression:

```
$content | @base64d
```

This decodes `$content` (base64 text of a PNG) and sends the raw PNG bytes.
(`@base64` is the inverse — encodes a string to base64 text.) And because the
body is jq, you can build a JSON object with computed fields, not just
interpolate variables:

```
[create-issue] File an issue upstream.

POST https://api.example.com/issues
Authorization: Bearer $token
{title: $title, body: $body, ts: (now | todate)}

HTTP 201
```

To merge an object argument into the body, jq's `+` does it — there is no
spread operator (jq 1.6 has no `...`):

```
$fields + {title: $title}
```

## Encrypted Parameters

An argument typed `encrypted` is sent in plaintext by the caller — over MCP or
the API, it's just a string in the tool's schema — but the tool never sees
that plaintext. Fresh Breath encrypts it on arrival, and from then on `$var`
*is* the ciphertext: store it, pass it along, return it; it's opaque.
(Non-string values are JSON-stringified before they're encrypted.)

`decrypt()` turns it back into plaintext, inside the tool, for the one place
that needs it. The classic use is an API key a user hands over once and the
tool spends many times — without the key ever coming back out of a tool:

```
[save-api-key] Remember the caller's Acme API key.

$api_key is encrypted
INSERT INTO settings (name, value)
  VALUES ('acme_key', $api_key)
  ON CONFLICT (name) DO UPDATE SET value = excluded.value
---
[list-widgets] List widgets from Acme with the saved key.

SELECT value FROM settings WHERE name = 'acme_key'

$key = decrypt(.rows[0][0])
GET https://api.acme.example/widgets
Authorization: Bearer $key

HTTP 200
```

Like `@base64d`, `decrypt` works wherever a jq expression does: assignments,
assertions, mutations and bodies. Headers, URLs and the `$`-variable parts
of those templates take variables, so decrypt into a variable first, as above.

Worth knowing:

- **Each service has its own key.** A value encrypted by one service's tool
  can only be decrypted by a tool in that same service. Two services sharing
  a `global` database can't read each other's encrypted columns — and
  deleting a service and creating it again makes its old ciphertext
  unreadable. (Renaming is fine.)
- **Plaintext is yours to guard once decrypted.** `decrypt()` hands back the
  real value; if a tool returns it in a shaping block or writes it to a
  column, it's out. That's occasionally what you want — mostly it isn't.
- **Encrypting is not hiding from the caller.** The caller typed the
  plaintext; this keeps it out of the database, the tool results and the
  model's context afterwards.
- Encrypted values can't be searched or compared in SQL — every encryption
  of the same value comes out different.
- FORM fields can't be `encrypted`.

## Response Shaping

A `{...}` block that follows a status line is a jq object expression whose
result replaces the raw upstream body — that's the tool's return value.
Shaping ends the tool right there; nothing after it runs. Inside the block,
`.` is the response that status line describes and `$name` is any variable
an earlier step assigned.

If you want to batch up several request responses and send them as one result,
assign each into a `$var` and build the result from the variables:

```
[get-anything] Two fetches, one answer.

GET https://httpbin.org/json

HTTP 200
$author = .slideshow.author

GET https://httpbin.org/headers
X-Test: 1

HTTP 200
$headers = .headers

{
  "slideshow_author": $author,
  "raw_headers": $headers
}
```

The caller sees only `slideshow_author` and `raw_headers` — the two upstream
bodies stay backstage. Note the rhythm: `.` always means *the response the
step just got*, so each assignment has to be written under its own request.
The closing block is the only place where all of them are in scope at once.

### Redacting and reshaping responses

Because shaping (and the bare statements before a request) are jq, you can do
far more than select fields. Strip secrets, add derived fields, encode
binary — all with jq's built-in `del`, `map`, `|=` and `+`:

```
[list-users] List users with secrets stripped and a URL added.

GET https://api.example.com/users
Authorization: Bearer $token

HTTP 200
.rows |= map(del(.password) | del(.api_key) | . + {url: ("https://api.example.com/users/" + (.id | tostring))})
{users: .rows}
```

`.rows |= map(...)` is a jq **update**: it runs the right side against each
element of `.rows` and stores the result back. `del(.password)` deletes the
field; `. + {url: ...}` merges a new field onto the object. The closing
`{users: .rows}` then shapes the (now-redacted) rows as the tool result.

Bare jq statements between a status line and the next request aren't limited
to updates — anything goes, including `assert(...; ...)` checks (see
Assertions) and assignments. They run in source order against the current
scope before the next request fires.

## SQL Steps — Querying a Database

A tool script step doesn't have to be an HTTP request. A step's verb can be a
SQL keyword instead of an HTTP method, and the tool becomes a query against a
SQLite database.

By default, these SQL tools point to an app's built-in `app.db` database.
In the service settings you can configure a global database - or a specific
app's database - to be used. (Can be useful for when you want multiple apps
to work out of the same database.)

```
[list-tasks] List tasks, newest first.

SELECT id, title, done
  FROM tasks
  WHERE done = $done
  ORDER BY created_at DESC
  LIMIT 20
---
[add-task] Add a task to the list.

INSERT INTO tasks (title, done)
  VALUES ($title, 0)
---
[migrate] Create the necessary tables if they don't exist.

CREATE TABLE IF NOT EXISTS tasks (
  id INTEGER PRIMARY KEY,
  title TEXT NOT NULL,
  done INT DEFAULT 0,
  created_at TEXT DEFAULT (datetime('now')))
```

Recognized verbs: `SELECT`, `INSERT`, `UPDATE`, `DELETE FROM`, `REPLACE`,
`WITH`, `CREATE`, `DROP`, `ALTER` (case-insensitive). A SQL step is the verb
line plus any **indented** continuation lines beneath it — it ends at the
first non-indented line, so indent your `WHERE` clauses and format the query
however reads best. Blank lines and indented `#` comments inside a step are
skipped. (And ensure that all closing parentheses end up indented as well.)

Again, all `WHERE`, `FROM`, `ORDER BY` and other clauses MUST be indented as
well!

The `DELETE FROM` spelling is load-bearing: SQL's DELETE is always followed
by `FROM`, and that's how the parser tells it apart from an HTTP
`DELETE https://…` request. Both kinds of step can live in one file.

There's no `HTTP 200`-style status line on a SQL step. SQL has no status code
— a failing statement fails the tool, and the absence of the line is the
signal.

### Variables are bindings, not splices

`$title` in a URL template is a string splice — escaped as a single path
segment in the path, query-escaped in the query (declare `$title is path`
to carry whole segments; see tool argument types above). `$title` in a SQL
step is a
**bound parameter** — compiled to a named SQLite binding at load time, so
there is no injection surface. Pretty nice - and the syntax is familiar from
the HTTP calls.

Two rules keep this honest:

- **No `$var` inside single-quoted string literals.** `WHERE name LIKE
  '%$term%'` can't be a binding, so it's a load-time error with a suggestion.
  Write `WHERE name LIKE $pattern` and let the caller pass `%frog%` — wildcards
  and all.
- **`$$` escapes a literal `$`** for the rare query that needs one.

For auth, `$token` works here too, bound like any other variable. But it's
much more useful to use `$token_id` - the user's Fresh Breath ID - to assign
data to them in 'user_id' columns in your database. If you need a string
version, use `$token_email` or `$token_sub` instead. Especially if you are
storing heterogenous users from different systems. (Like if you need to store
data for users that don't have Fresh Breath accounts!)

Objects and arrays bind as JSON text, ready for SQLite's JSON functions.
An `IN` list is the classic case, with no string-building:

```
$ids is array
SELECT * FROM notes
  WHERE id IN (SELECT value FROM json_each($ids))
```

(The `{"$blob": "<base64>"}` wrapper is the exception: it still binds as
bytes.)

As for `?`-annotated optional parameters, any omitted bind as `NULL`,
while an explicit empty string stays `""` — the difference between "not
given" and "given as nothing" survives the trip to the database.

### Working with the result

A SQL step's result is the same object the database API returns:

```
{
  "columns": ["id", "title", "done"],
  "rows": [[1, "Feed the frogs", 0]],
  "rowsAffected": 0,
  "lastInsertId": 0,
  "truncated": false
}
```

So `.rows`, assignments, and `{...}` shaping blocks all work against it,
exactly as they do after an HTTP response:

```
[recent-tasks] The ten most recent open tasks.

SELECT id, title
  FROM tasks
  WHERE done = 0
  ORDER BY created_at DESC
  LIMIT 10

{
  "tasks": .rows,
  "tasks_columns": .columns
}
```

And because steps are steps, HTTP and SQL mix freely in one tool — fetch from
anywhere, store locally:

```
[import-issue] Fetch a GitHub issue and file it locally.

GET https://api.github.com/repos/$owner/$repo/issues/$number
Authorization: Bearer $token

HTTP 200

$title = .title
$body = .body

INSERT INTO issues (title, body, source)
  VALUES ($title, $body, 'github')

{
  "imported": .lastInsertId
}
```

Great for adding logging and caching to your API call tools.

### Full-text search with FTS5

SQLite's FTS5 module is compiled into Fresh Breath, so a real search box —
stemming, ranking, highlighted excerpts — is three tools and no new
dependency. The index is a virtual table you create like any other table,
which means your migration tool builds it:

```
[migrate] Build the note index.

CREATE VIRTUAL TABLE IF NOT EXISTS notes USING fts5(title, body)
---
[add-note] File a note.

INSERT INTO notes (title, body)
  VALUES ($title, $body)
---
[search-notes] Search notes, best match first.
# $query is FTS5 match syntax: bare words, "quoted phrases", prefix*, AND/OR/NOT.

SELECT title, snippet(notes, 1, '<b>', '</b>', '…', 10) AS excerpt
  FROM notes
  WHERE notes MATCH $query
  ORDER BY rank
  LIMIT 20

{
  "hits": .rows
}
```

Every column in an FTS5 table is text and every one is indexed — there are no
types to declare, which is why the `fts5(...)` list looks so bare.

Three things are worth knowing before you write the search tool:

- **`MATCH $query` is a binding, not a splice.** Same rule as everywhere else
  in a SQL step, and it's the whole reason a model calling `search-notes`
  can't turn it into something else. What the caller passes is a *match
  expression*, so the wildcard is theirs to supply: `frog*` finds frogs and
  froggy, `"jumping frogs"` is a phrase, `frog NOT toad` does what it says.
  A malformed expression comes back as an error from SQLite, not a crash.
- **`ORDER BY rank` sorts by relevance.** FTS5 fills `rank` in for you with
  bm25 scoring (more negative is better, so plain ascending order is
  correct). `bm25(notes)` gives you the number itself if you want to show it,
  and column weights go in the same call: `bm25(notes, 10.0, 1.0)` says a
  title hit is worth ten body hits.
- **`snippet()` and `highlight()` build the excerpt.** The arguments to
  `snippet` are the table, the column index (0-based, or -1 for "wherever
  the match is"), the opening and closing markers, an ellipsis, and a token
  budget. `highlight()` is the same idea without the trimming.

Note that the markers in `snippet(notes, 1, '<b>', '</b>', …)` are plain SQL
string literals with no `$` in them, so the no-variables-inside-quotes rule
never comes up. If you want the caller to choose the markers, that's what a
binding is for.

**Indexing a table you already have.** Point the index at the real table with
`content=` and keep the two in step with triggers. Remember that a SQL step
is the verb line plus its *indented* continuation, so the entire trigger body
— `END` included — has to sit indented under the `CREATE`:

```
[migrate] Index the tasks table.

CREATE VIRTUAL TABLE IF NOT EXISTS tasks_fts
  USING fts5(title, body, content='tasks', content_rowid='id')
---
[migrate-triggers] Keep the index in step with the table.

CREATE TRIGGER IF NOT EXISTS tasks_ai AFTER INSERT ON tasks BEGIN
    INSERT INTO tasks_fts(rowid, title, body) VALUES (new.id, new.title, new.body);
  END
```

(You'll want the matching `AFTER DELETE` and `AFTER UPDATE` triggers too —
the FTS5 documentation spells out the `'delete'` command rows they need.)

**Tokenizers** ride along in the create statement: `tokenize='porter
unicode61'` gets you English stemming, so a search for *jump* finds
*jumping*. `unicode61` alone folds case and accents without stemming;
`trigram` makes substring search possible at the cost of a bigger index.
Choose once — changing a tokenizer means rebuilding.

**Housekeeping** is done by inserting into the table's own name, which looks
strange the first time: `INSERT INTO notes(notes) VALUES('optimize')` merges
the index's internal segments and is worth a scheduled task on a busy index.

Each FTS5 index quietly adds five internal tables — `notes_data`,
`notes_idx`, `notes_content`, `notes_docsize`, `notes_config`. Fresh Breath
hides those from `db_schema`, so a model reading the schema before writing a
query sees `notes` and its `CREATE VIRTUAL TABLE` line and isn't tempted to
go rummaging in the shoebox.

### Which database does a service target?

The database isn't declared in the tool script. It's service configuration,
set in the control panel when creating the virtual service:

| Database target | Meaning |
|---|---|
| *(unset)* | Each linked app gets its own database. The common case. |
| `global` | A database shared across apps (name it in the database name field). |
| `app:<nonce>` | Pinned to one specific app's database. |

With the default (unset) target, one set of queries links to many apps and
each app reads and writes its own file — reuse without sharing. The database
name defaults to `app`, and databases are created on first touch, so there's
no registration step: your `CREATE TABLE IF NOT EXISTS` tool is the migration.

Two access facts worth knowing in plain words:

- **Over MCP, default-target SQL tools gain a required `app_nonce` argument**
  — the server adds it to the tool schema, because an MCP client has no
  ambient app. (The name `$app_nonce` is therefore reserved in your scripts.)
  Browser-side calls supply the app automatically.
- **On the browser path, the app↔service link is the whole grant.** A public
  page can run every SQL tool linked to its app — which is how a public
  guestbook is supposed to work, but it means a `global`-target service
  linked to an unsecured app hands its visitors the shared database. Link
  global services sparingly.

The engine behind these steps is hardened SQLite: ATTACH and extension
loading are refused, PRAGMA is allowlisted to a handful of read-only ones
(schema inspection, plus the one FTS5 reads on every write), statements run
under a 5-second deadline, and results cap at 10,000 rows — reported honestly
as `"truncated": true` rather than silently shortened.

> ⚡ **YOUR TABLES BECOME MCP TOOLS**
>
> Virtual services are already mounted at `/mcp/{name}`, so a parameterized
> SQL step is an MCP tool with no additional work — named, typed, bound. The
> caller varies the bindings, never the query, so a model calling
> `recent-tasks` can't be talked into `DROP TABLE` no matter how confidently
> it asks.

## Watching Calls — WATCH

An app can watch a service — `svc.watch()` in frbr.js, which streams
`/service/watch/{id}` — and hear about changes the moment they happen.
Nothing is reported by default: a tool reports only if its script has a
`WATCH` directive, and it reports the moment the run passes the directive —
not when the call finishes. Put it right after the step that changed
something:

```
[add-item] Add an item to a list.

INSERT INTO items (list_id, name) VALUES ($list_id, $name)
WATCH $list_id
---
[rename-list] Rename a list.

UPDATE lists SET name = $name WHERE id = $list_id
WATCH
---
[list-items] Read a list. (Not watched — reads don't change anything.)

SELECT name FROM items WHERE list_id = $list_id
```

A bare `WATCH` sends `{"tool": "rename-list"}`. `WATCH <expr>` does that
too, and evaluates a jq expression whose result rides along as the event's
key: `{"tool": "add-item", "key": 12}`. A page that shows list 12 can
refresh when it sees that key, and ignore the rest. The expression is jq,
the same as anywhere else: `WATCH {list: $list_id, kind: "item"}`,
`WATCH .rows[0].id`.

`WATCH` runs where it sits, like an `assert`: `.` is the response the last
step returned, `$vars` are whatever has been assigned by then, and `.`
passes through unchanged. Because it reports when the run reaches it, not
when the call finishes, placement is yours to get right: a tool that fails
*after* its `WATCH` has already reported — usually what you want, since the
change happened — while one that fails *before* it reports nothing. A tool
can have more than one, and each `WATCH` the run passes sends its own
event. A `WATCH` after a shaping block never runs, because shaping ends
the tool, so put it before the shaping block. A `WATCH` the run already
passed still counts when an elicitation suspends the step, and the resumed
step doesn't report it again.

Reports arrive however the call arrived: from an app's pages, over MCP (an
agent, a scheduled task) or resumed after an elicitation. Only virtual
services report — a task service's tasks and a proxied `api` service's
fetches send nothing, so a watch opened on one stays quiet. A page that
needs live updates should watch a virtual service.

> **A WATCH key is broadcast.** Watchers see every caller's calls, not just
> their own, and anyone who can open the app can watch. Whatever a `WATCH`
> expression returns goes out to every one of them. `WATCH $list_id` is
> fine; `WATCH .customer` hands them the record. That's why it's written in
> capitals: its result leaves the tool through the protocol. Key on ids, not
> on contents. The `$token*` built-ins are refused outright (saving the file
> fails), so a key can never say who made the call.

A page never hears about its own calls: frbr.js names each page load
(`X-Frbr-Client`), and its watch skips the calls that carry its name. Calls
over MCP carry none, so every watcher hears those.

> **Mind feedback loops.** That skip covers one page, not two. A page that
> refreshes by calling a tool with a `WATCH` on it hears its own refresh echo
> back from every *other* open page. Keep `WATCH` on the tools that change
> things, never on the reads a refresh calls, and the loop never starts.

## App Services — Every App Has One

Every app comes with its own virtual service, ready to fill: no service to
create, no link to make. It's named for the app's nonce — an app with the
nonce `aB3xK9mQ2p` has the service `app:aB3xK9mQ2p` — and starts blank.
The nonce is the name so the address is fixed: renaming the app (or changing
its route) moves nothing.

- **Write its tools** like any virtual service: `write_service_file` with
  `name: "app:aB3xK9mQ2p"` over MCP, the **Edit** button under *App service
  tools* on the app's page, or `POST /api/apps/{nonce}/service/files`.
- **Call it** over MCP at `/mcp/app:aB3xK9mQ2p`, or from the app's own pages
  with `login("/mcp/app:aB3xK9mQ2p")` and `callTool` — which goes to
  `/service/call/app:aB3xK9mQ2p`. The app's own pages can also use the bare
  form — `/mcp/app:` and `/service/call/app:` — which resolves to the
  current app's nonce, so a page can name its service without naming its
  nonce (`login("/mcp/app:")` answers with the canonical nonce URL).

It answers to its app. The app's gate (*Protected by*) guards it on both
paths; only that app's pages can call it — other apps can't link it; anyone
who can edit the app can edit its tools; and its SQL steps always use the
app's own database, so no `app_nonce` argument is needed over MCP. It has no
outbound credential, so `$token` is the caller's own. The definition is
stored with the app and deleted with it.

## Elicitation Steps — FORM and URL

Some tools need the *user*, not the model, to supply input: an approval, a
consent checkbox, a link to open in a browser. Two directives do this. Both
suspend the tool at the step: the MCP host shows its elicitation UI, the user
answers, and the tool resumes with the answer. The variables the form or URL
step need must be captured into `$vars` (assignments or caller params)
*before* the step — the step's output replaces the whole scope, so
capture-first is the authoring idiom.

### FORM — ask the user for values

```
[send-payment] Send a payment after explicit user approval.

$amount = .quote.total

FORM "Send $amount to the payee?"
    $confirm is boolean
    $memo is string?
```

- The message is interpolated like any template and may be quoted or plain
  (no escapes in either — don't put `"` in the message).
- Fields are declared on **indented lines under the directive**. Supported
  types: `string`, `number`, `boolean`, `enum:a,b,c`, and format-typed
  strings (`email`, `uri`, `date`, `date-time`). Trailing `?` marks the field
  optional (blank → `""` on resume).
- Field names join the tool's *defined* set and are never caller parameters —
  the user, not the model, fills them.
- The accepted form content **replaces the scope**, like a step response.
- If the user declines or cancels, the tool returns an error saying so.
- Objects and arrays are parse errors — elicitation is flat primitives only.

### URL — hand the user a link

```
URL <template> [message]
```

Two behaviors, depending on position:

- **Mid-script URL** (more work follows, or a `{shaping}` block anchors to
  it): the tool suspends, the host is handed the URL through elicitation, and
  the run resumes when the user finishes — see the completion callback below.
- **URL as the LAST step with no shaping after it**: pure hand-off. No
  elicitation happens at all; the resolved link lands in scope as
  **`.handoff_url`** and is included in the tool result. (An eager
  elicitation here would write its completion notification to the wire
  *before* the input-required result it relates to, hanging spec-conscious
  hosts.)

### The completion callback and $elicitation_url

A mid-script URL step usually needs the out-of-band site to send data back
(an OAuth code, a signed confirmation). Fresh Breath serves a public callback
at `/api/elicitation/{id}` — GET turns query params into the payload, POST takes
a JSON body. The author interpolates the built-in **`$elicitation_url`**
(reserved, unshadowable, query-escaped) into their link:

```
[callback] Out-of-band flow gated on the completion callback.

URL https://idp.example.com/authorize?redirect=$elicitation_url "Authorize, then come back"
GET https://api.example.com/verify/$code

HTTP 200
```

When the user finishes, the target hits the callback; its payload becomes the
resumed scope (here `$code`), hosts holding the URL prompt open are notified,
and the tool continues.

### Limitations

- Tool names marked with an exclamation mark are app-only (not for MCP use).
  The mark is not considered part of the tool's name.
- URL-mode elicitation cannot return data *through MCP* — data arrives only
  via the completion callback. URL steps are hand-off semantics.
- Old-protocol hosts (pre-2026-07-28) are bridged by the SDK with a blocking
  prompt, which works for FORM steps; but such a host re-invokes the tool at
  most once, so a tool with *multiple* elicitation steps will surface its
  second suspension raw. Prefer one elicitation step per tool for
  compatibility.
