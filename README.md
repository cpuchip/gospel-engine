# gospel-engine

A project to contain all the tools needed to make the gospel library come alive with search and index capabilities, this depends on having the gospel library downloaded (see [gospel-library-downloader](https://github.com/cpuchip/gospel-library-downloader), a tool to download the Gospel Library from the Church of Jesus Christ of Latter-day Saints into Markdown).

The hosted server runs at **engine.ibeco.me**: a PostgreSQL + pgvector backend with keyword (FTS), semantic (vector), and hybrid search over scriptures, conference talks, manuals, books, and study aids.

## Using it as an MCP server

The same tools — `gospel_search`, `gospel_get`, `gospel_related`, `gospel_citations`, `gospel_list`, and Strong's `strongs_define`, `strongs_search`, `strongs_for_verse` — are available two ways:

### 1. Remote HTTP MCP (recommended — no local binary)

The server exposes a streamable-HTTP MCP endpoint at `/mcp`, exa-search / dnd-tools style. A bridge or client dials it directly:

```
https://engine.ibeco.me/mcp?key=<GOSPEL_MCP_KEY>
```

The key rides in the URL query. It is set on the server via the `GOSPEL_MCP_KEY` environment variable (see `.env.example`); an unset key fails closed (every `/mcp` request is rejected).

Example client config (Claude Code / VS Code style):

```json
{
  "gospel-engine": {
    "type": "http",
    "url": "https://engine.ibeco.me/mcp?key=YOUR_KEY_HERE"
  }
}
```

For a substrate bridge that resolves `$env:` placeholders, the URL can carry one (e.g. `https://engine.ibeco.me/mcp?key=$env:GOSPEL_MCP_KEY`).

### 2. Local stdio client (`gospel-mcp`)

The `gospel-mcp` binary is a thin stdio bridge that translates MCP JSON-RPC into the server's REST API (`/api/search`, `/api/get`, `/api/related`, `/api/citations`, `/api/strongs/*`, `/api/list`) using a `Bearer stdy_…` token (`GOSPEL_ENGINE_TOKEN`). It still works and is self-updating; the cross-compiled binaries are served from `/download/gospel-mcp-{os}-{arch}`. Prefer the remote HTTP MCP above unless you specifically need a local process.

## Related passages (`gospel_related`)

`/api/related` walks the links the library itself makes, with no model involved: chapter footnotes (the same rows as `gospel_get ... cross_refs`), the verse lists of Topical Guide, Bible Dictionary and Guide to the Scriptures entries, and the scripture citations in each conference-talk and manual paragraph. Seed it with a `reference` (verse, range or chapter) or with `type` (`talks`, `manuals`, `study_aids`) and `id`; `hops` is 1 or 2, `kinds` narrows to `verses`, `talks`, `manuals`, `aids`. Results are ranked by hops, then by how many links reach them, and each carries `via` (the first link's type and direction, and on two hops the passage in between). The edges live in `graph_edges`, rebuilt after every index pass that changed content (`POST /api/admin/rebuild-graph` rebuilds on demand).

## Citations (`gospel_citations`)

`/api/citations?reference=Ether 12:27` (a verse or a verse range) answers who has cited it, live, from the [BYU Scripture Citation Index](https://scriptures.byu.edu/). The data is BYU's; every response says so (`source`, `source_url`) and every citation links back to it in the index (`index_url`), and to the talk at churchofjesuschrist.org when the index gives one (`talk_url`). The engine is a light client: one upstream request per uncached lookup, a User-Agent naming the engine and a contact address (`CITATION_CONTACT`), answers kept for a day (at most 5,000), no crawling or pre-fetching, and the per-token rate limit in front.

## Strong's concordance (`strongs_define`, `strongs_search`, `strongs_for_verse`)

`/api/strongs/define?number=G26`, `/api/strongs/search?word=love` and `/api/strongs/verse?reference=John 3:16` serve the
dual lexicon and the KJV's word-by-word Strong's tagging; `/api/get?reference=...&strongs=true` adds the tagging to Old
and New Testament verses. The tagging is CrossWire's KJV module (lemma numbers, unpadded), loaded once on the server by
`scripts/strongs` (see its README); no source data is committed here.

Attribution: Strong's Concordance (James Strong, 1890; public domain) via OpenScriptures (CC BY 4.0 / CC BY-SA). Modern
glosses: STEPBible TBESH/TBESG, Tyndale House (CC BY 4.0). KJV with Strong's numbers: CrossWire Bible Society's KJV module
(GPL; OT Strong's from The Bible Foundation; NT from the KJV2003 Project).

## Sign-in and the key page (`/keys`, `/privacy`)

People sign in with Google at `/keys` and create (shown once), see and revoke their own `stdy_` keys there; `/privacy`
states what is kept. It follows ibeco.me's sign-in: the same OAuth client, a one-time state that expires in 5 minutes,
30-day server-side sessions (only a hash of the cookie's value is stored) in an HttpOnly, Secure, SameSite=Lax,
host-only `engine_session` cookie. The scope is `openid email` only. Keys minted here are ordinary (never admin),
owned as `google:<sub>`, at most 10 live per person, 600 requests a minute each (the same as ibeco.me's keys). Deleting the account removes its keys,
sessions and user row at once. Configure with `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET`, `GOOGLE_REDIRECT_URL`
(`https://<host>/auth/google/callback`, registered on the client); unset, sign-in is off and `/privacy` still serves.
`COOKIE_SECURE=false` only for local http. Tables: migration `006_signin.sql`.

## Rate limits

Each `stdy_` token carries a rate limit (`api_tokens.rate_limit`, default 600 requests a minute; keys issued earlier keep the limit they were given), enforced per token across the REST API and `/mcp` together: a bucket of that many requests that refills at that rate. An empty bucket answers `429 Too Many Requests` with `Retry-After` in seconds. Admin tokens (minted only inside the container; ibeco.me's service token is one, and it carries every ibeco.me reader's lookups) get at least 6,000 a minute; the legacy shared `GOSPEL_MCP_KEY` is not limited. Buckets live in memory, so a restart refills them.

## Search and semantic embeddings

Search runs entirely server-side, so semantic results are identical whether the caller used the HTTP MCP endpoint, the stdio client, or the REST API. Query-time embeddings use an OpenAI-compatible backend (`EMBEDDING_URL`, default `nomic-embed-text-v1.5`); when that backend is unreachable, keyword and hybrid search still work and semantic degrades gracefully (see `/api/health`).

## Releasing changes to `main`

Pushing to `main` deploys the server and rebuilds the `gospel-mcp` binaries served from `/download/gospel-mcp-*`, so anyone who downloads the program after that gets the new one. Before pushing to `main`:

1. Run the new `gospel-mcp` against the live server for a handful of calls.
2. Run the previous `gospel-mcp` (built from the current `main`) against a local copy of the new server for a handful of calls.

`gospel-mcp` can update itself at startup when the server reports a different version. Default builds all report `dev`, so this does nothing unless `VERSION` is set. Never set `VERSION` for the server image without building the client binaries with the same value: the client would download and restart at every start.
