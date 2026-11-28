# App counts (app.lamdis.ai)

The hosted appeals app keeps its own aggregate counts. Nothing goes to a third
party, and no script from anyone else runs in the app. Code: `node/internal/api/funnel.go`.

## What is counted

Each counter is `(UTC day, step, source) -> number`. There is nothing else in it:
no account or case IDs, no IP addresses, no case text, no free-form fields.

| step | counted when | at most |
|---|---|---|
| `visit` | an account calls the app's API that day | once per account per day |
| `case_start` | a denial letter is uploaded and a case opens | once per case |
| `read_done` | the first successful read of a case | once per case |
| `letter_done` | the first appeal letter is drafted for a case | once per case |
| `doctor_link` | the doctor's-office link is made | once per case |
| `doctor_upload` | the doctor's office first uploads a file | once per case |
| `appeal_sent` | the person marks the appeal as sent | once per case |

`source` is where the account first arrived from: `utm_source/utm_content`
from the address the app was opened at, such as `lamdis.ai/home` or
`lamdis.ai/appeal-external-review-request-letter`. The lamdis.ai buttons add these
tags (`lamdis-landing/content/cta.js`). With no tags, the source is `(direct)`.
Values that aren't short slugs (`[a-z0-9._-]`, up to 64 characters) are dropped.
After 300 distinct keys in a day, further new ones count as `other`.

How the source travels: the app page reads the utm tags, removes them from the
address bar, keeps them in `localStorage["lamdis.from"]`, and sends them as the
`X-Lamdis-From` header on API calls. The server stores the first one it sees for
an account in `<account>/funnel.json` (`source`, `content`, and `seen`, the last
day the account was counted as a visit). That file is deleted with the account.

Totals live in `<host root>/.funnel.json` on the app's data volume.

## Reading the numbers

```
sh ops/stats.sh            # last 30 days, by day and by source
sh ops/stats.sh -days 7
sh ops/stats.sh -json      # raw rows
```

The script signs `GET /ops/stats` with the owner's key at
`~/.lamdis/ops-stats.key` (a base64 ed25519 seed). The server checks it against
the public key in `funnel.go` (`opsStatsPubKey`; `LAMDIS_OPS_PUBKEY` overrides it)
and rejects a signature more than five minutes old. Any other request gets a 404.
If the key is lost, make a new pair, put the public half in `opsStatsPubKey`,
and deploy.

To read the landing-to-app funnel, divide `case_start` for a source by the
`appeal_cta` clicks PostHog shows for that page. Divide `letter_done` by
`case_start` to see how many cases get as far as a letter.
