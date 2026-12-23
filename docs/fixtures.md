# Fixtures: reviewing and sharing a golden store as text

A golden store (`cases.db`) is a SQLite file. Git can store it, but it cannot show what changed in it or merge two people's changes. For that, llmtap has a text form: one line of JSON per case.

```sh
llmtap export --store cases.db -o cases.jsonl    # store → text
llmtap import --store cases.db cases.jsonl       # text → store
```

## What the export guarantees

- **One case per line**, sorted by request hash (then by copy number, for cases recorded with `--no-dedup`).
- **The same cases always give the same bytes.** The order cases were recorded in, and the store's internal row ids, do not appear. Adding a case adds one line; removing one removes one line.
- **Nothing is rewritten for the sake of encoding.** Text is not HTML-escaped and numbers keep the spelling the provider received (`0.10` stays `0.10`). Requests and responses are written without insignificant whitespace.
- **Export, import, export gives an identical file**, also across machines.

## What import does

- **Creates the store** if there is none.
- **Skips what is already there.** A case is identified by its request hash and copy number. Importing a file twice changes nothing the second time, and hit counts are not raised: an import is not a sighting.
- **Redacts every line again**, with the redaction rules in your current configuration. A text file can be edited by hand, so nothing in it is trusted. If a line now contains a key, an email address or anything else your rules catch, it is redacted on the way in and the summary says which rules fired, without printing the values. The provider-neutral view of each case is rebuilt from its redacted request and response, not taken from the file.
- **Is all or nothing.** If any line cannot be read, nothing is imported and the error names the line.

## Which file to commit

Pick one and stay with it.

| Commit | Good for | Cost |
|---|---|---|
| `cases.jsonl` (recommended for teams) | Reviewable diffs, mergeable, a planted secret is visible in review | Run `llmtap import` after checkout or merge to build the store |
| `cases.db` | Nothing to rebuild | Opaque diffs; two people recording at once means a binary conflict |

With `cases.jsonl` committed, add `*.db` to `.gitignore`. A merge conflict in the file is a conflict between whole lines; keep both lines unless they have the same request hash and copy number, in which case keep either.

`.llmtap/` (the redaction salt and the run store) is never committed; llmtap puts a `.gitignore` in it.

## Things to know

- **Headers are filtered on import** by the allowlist in the importing configuration. A header that was kept at record time because of `redact.allow_headers` is dropped on import by a configuration that does not allow it.
- **A different salt is fine.** Values that were already redacted are left alone whatever salt the importing machine has. Only values newly redacted during an import get that machine's placeholders.
- **`llmtap cases` works on the store, not on the text file.** Import first.
- **Optional scope: private cases stay private.** With the optional route table (architecture §22), export lines also carry `route`, `agent` and `egress`. A case captured through a private route has `"egress": "local"`, and import keeps it, so the case is never replayed or judged on a hosted model. Treat a diff that removes that marker as a security change in review. Research stores (§21) cannot be exported at all.
