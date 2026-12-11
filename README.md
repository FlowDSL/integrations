# FlowDSL integrations

Shareable [FlowDSL](https://flowdsl.com) nodes for people's own mail and calendar accounts (Microsoft 365 / Outlook, Gmail and Google Calendar, any mailbox over IMAP + SMTP) and for online shops (Magento Open Source / Adobe Commerce, read-only).

Every node is a standard FlowDSL node manifest, so it shows up in FlowDSL Studio's palette and runs in any FlowDSL runtime: in-process in Go (Redelay), or over the FlowDSL `node.proto` gRPC contract.

> **Status: handlers, first provider and OAuth done, not yet tested against a live mailbox.** The node handlers ([`nodes`](nodes)) run every manifest here, and the Microsoft 365 provider ([`msgraph`](msgraph)) does the work on Microsoft Graph. Both are tested against fakes. Until a live Microsoft 365 test passes, every manifest keeps `"published": false` and `x-providers` says `planned`.

## Nodes

| Node | Kind | In → out | What it does |
|---|---|---|---|
| `flowdsl/mail-new` | source | — → `EmailReceived` | New email in a mailbox, polled with a provider cursor |
| `flowdsl/mail-list-recent` | integration | `RecentMailRequested` → `RecentMail` | The newest emails (up to 50), newest first. Moves no cursor and changes nothing: for dry runs |
| `flowdsl/mail-get-thread` | integration | `EmailReceived` → `MailThread` | The conversation, with the owner's own messages marked |
| `flowdsl/mail-label` | action | `MailChangeRequested` → `MailChanged` | Label, Outlook category or IMAP keyword |
| `flowdsl/mail-move` | action | `MailChangeRequested` → `MailChanged` | Move to a folder |
| `flowdsl/mail-draft` | action | `DraftRequested` → `DraftSaved` | Save a draft. Never sends |
| `flowdsl/mail-send` | action | `DraftApproved` → `MailSent` | Send a saved draft, **only with the owner's approval** |
| `flowdsl/mail-forward` | action | `ForwardApproved` → `MailSent` | Forward, **only with the owner's approval** |
| `flowdsl/calendar-freebusy` | integration | `TimeRange` → `BusySlots` | Busy times only, never titles or attendees |
| `flowdsl/calendar-create-event` | action | `EventRequested` → `EventCreated` | Add to the owner's own calendar, no invitations sent |
| `flowdsl/calendar-respond` | action | `EventResponseApproved` → `EventResponded` | Answer an invitation, **only with the owner's approval** |
| `flowdsl/shop-order-lookup` | integration | `OrderLookupRequested` → `OrderLookup` | The asker's order, status and tracking, **only if the order's email is theirs** |
| `flowdsl/shop-low-stock` | integration | `StockRequested` → `StockLevels` | Products at or below a quantity, lowest first |
| `flowdsl/shop-customer` | integration | `CustomerLookupRequested` → `CustomerLookup` | The shop's customer record for an email (no address or phone) |

Manifests: [`nodes/*.flowdsl-node.json`](nodes). Packets: [`packets/*.schema.json`](packets).

## How the definitions follow FlowDSL

| FlowDSL | Here |
|---|---|
| Node manifest valid against [`flowdsl-node.schema.json`](https://github.com/flowdsl/spec/blob/main/schemas/flowdsl-node.schema.json), id `namespace/slug` | `nodes/<slug>.flowdsl-node.json`, ids `flowdsl/<slug>`. CI validates every manifest against the spec |
| Ports carry a named packet with an inline JSON Schema | packets are written once in `packets/`. `npm run build` copies each port's packet into its manifest, so manifests stay self-contained |
| `settingsSchema` with `x-ui` hints | per node: folder, limits, poll interval… |
| Saved presets through `x-profile-kind` | the **account** is a profile of kind `mail-account` or `calendar-account` ([`profiles/`](profiles)). The host fills the picker with the owner's connected accounts |
| Secrets as `format: password` + `x-ui.secret: true` | only inside account profiles. CI fails a node whose settings look like a credential |
| camelCase fields, PascalCase packets | the same |
| Permission scopes per provider: `x-scopes` ([spec](https://github.com/flowdsl/spec/blob/main/docs/reference/revisions.md#66-node-manifests)) | generated from the Go scope tables (`oauth/providers.go`, and `magento.ACL` for the Magento admin resources a shop node reads with → `scopes.json` → each manifest), so a tool that doesn't run Go sees what a node needs. Each table lists the profile kinds it covers (`kinds`); a node gets the tables of its kind |
| Strict semver, classes computed by the [compatibility rules](https://github.com/flowdsl/spec/blob/main/docs/reference/revisions.md#6-compatibility) | CI refuses a manifest change whose version bump is too small ([Versions and releases](#versions-and-releases)) |

## Running the nodes

Each manifest's `runtime.handler` names a type in [`nodes`](nodes). The host builds them with its credentials store and cursor store:

```go
import "github.com/flowdsl/integrations/nodes" // also registers the providers

handlers := nodes.New(nodes.Deps{Credentials: vault, Cursors: state})
draft := handlers["flowdsl/mail-draft"]          // a flowdsl-go node.NodeHandler
_ = draft.Init(node.Settings{"account": profileID})
out, err := draft.Handle(ctx, input)              // DraftRequested → DraftSaved
```

As a **component set** (flowdsl-go `pkg/component`), for a host that carries several modules:

```go
h := component.NewHost()
component.Provide[connect.Credentials](h, vault)
component.Provide[connect.Cursors](h, state) // mail-new only
idx, err := component.NewIndex(nodes.Set(), other.Set())
n, _ := idx.Node("flowdsl/mail-draft")   // Input fields, Effect, DryRunVerb, Check
draft, err := n.New(h)                   // a fresh handler per placement
```

`nodes.Set()` declares, for every packet node:
- its input fields (from its packet type);
- its effect: reads; writes (`mail-label`, `mail-move`, `mail-draft`); or acts in the person's name (`mail-send`, `mail-forward`, `calendar-create-event`, `calendar-respond`);
- a dry-run verb and check.

`mail-new` is a source, not a step, so it is not in the set.

- **Packet nodes** (all except `mail-new`) are standard flowdsl-go `node.NodeHandler`s. `Init` takes the node's settings, and the manifest's defaults and limits apply. `Handle` takes one packet and emits one. Packets are decoded strictly, so a field the packet schema doesn't define is rejected.
- **`mail-new` is a source,** because one check can find many emails and a node output holds one packet per port. The host:
  1. calls `(*nodes.MailNew).Poll` every `PollInterval()`;
  2. starts **one flow run per email**;
  3. stores the returned cursor only after those runs finish, so a crash re-delivers emails instead of losing them.

  The first poll returns no email, only a cursor: a newly connected mailbox starts from now.
- **Approval comes first.** `mail-send`, `mail-forward` and `calendar-respond` check the packet's `approval` before resolving the account. A packet without one never reaches the host's vault or the mailbox.
- **Errors carry FlowDSL error codes** so the runtime knows whether to retry:

  | Cause | Code |
  |---|---|
  | Throttling | `RATE_LIMITED` |
  | Provider or network failure | `TEMPORARY` |
  | Timeout | `TIMEOUT` |
  | Bad packet or setting | `VALIDATION` / `INPUT_MISSING` |
  | Missing approval, revoked account, anything unknown | `PERMANENT` (no endless retries) |

  A revoked or expired account is also reported to the host through `Credentials.Invalid`.

## Providers

| Provider | Package | Mail | Calendar | Status |
|---|---|---|---|---|
| Microsoft 365 / Outlook | [`msgraph`](msgraph) | ✓ | ✓ | library done, tested against a fake Graph server; no live tenant test yet |
| Gmail | [`gmail`](gmail) | ✓ | — | library done, passes the conformance suite against a stateful fake of the Gmail API; no live mailbox test yet |
| Google Calendar | [`gcal`](gcal) | — | free/busy only | `FreeBusy` done, tested against a fake Calendar API; adding events and answering invitations not built; no live calendar test yet |
| IMAP + SMTP | [`imapsmtp`](imapsmtp) | ✓ | — | library done, passes the conformance suite against a real IMAPS/SMTPS server (GreenMail in a throwaway container); no live provider test yet |
| Magento Open Source / Adobe Commerce | [`magento`](magento) | shop (read-only) | — | library done, tested against a fake store built from Magento's documented service contracts; no live store test yet |
| WooCommerce | [`woocommerce`](woocommerce) | shop (orders, read-only) | — | tested against made-up answers in the wc/v3 REST API's shape; no live shop test yet |
| Shopify | [`shopify`](shopify) | shop (orders, read-only) | — | tested against made-up GraphQL Admin API answers; no live store test yet |

### Capabilities: one account, many flows

A flow doesn't name a provider. It asks for an account of a **profile kind** with a set of **capabilities** (in coded's marketplace profile, `x-marketplace.connections.<name>: {profileKind: mail-account, needs: [read, label, draft]}`). Any of the owner's accounts whose provider offers that kind and those capabilities can be bound, and one account can serve every flow that asks for its kind.

[`connect/capabilities.go`](connect/capabilities.go) holds this as data, so a host can check a binding without importing a provider:

| Capability | Kind | Nodes |
|---|---|---|
| `read` | mail-account | mail-new, mail-list-recent, mail-get-thread |
| `label` | mail-account | mail-label |
| `move` | mail-account | mail-move |
| `draft` | mail-account | mail-draft |
| `send` | mail-account | mail-send, mail-forward (always with the owner's approval) |
| `freebusy` | calendar-account | calendar-freebusy |
| `write` | calendar-account | calendar-create-event |
| `send` | calendar-account | calendar-respond (with approval) |
| `orders` | shop-account | shop-order-lookup |
| `stock` | shop-account | shop-low-stock |
| `customers` | shop-account | shop-customer |

- `connect.NodeNeeds` maps each node to its kind and capability.
- `connect.NeedsFor(nodeIDs...)` gives what a flow's nodes need.
- `connect.Providers[name].Offers` lists what each provider offers per kind, and `Limits` says in plain words what it does differently or can't do. `Covers(kind, needs)` returns what's missing.

For OAuth providers, what an account can do also depends on the scopes it granted: the scope tables in [`oauth`](oauth) say which scopes each node needs.

### Conformance suite

[`mail/mailtest`](mail/mailtest) is one suite every mail provider runs against its own fake or a throwaway server. It checks the rules the nodes rely on:

- mail-new starts from now, returns oldest first, never repeats after a committed cursor, and re-delivers after an uncommitted one;
- mail-list-recent is newest first and moves nothing;
- threads come oldest first;
- labels, moves and drafts are idempotent per key, including a move retried with the id from before the move;
- a reply draft with no `to` goes to the original's Reply-To, else its sender, and to no one else;
- nothing is sent without approval, and a retried send or forward goes out once.

It tests exactly the capabilities `connect.Providers` says the provider offers, so a provider can't claim one it doesn't pass. `msgraph` runs it against a stateful fake of Graph (`msgraph/conformance_test.go`), `gmail` against a stateful fake of the Gmail API (`gmail/conformance_test.go`), `imapsmtp` against a real server, GreenMail, started in a throwaway container (`IMAPSMTP_TEST_IMAGE` picks the image, `IMAPSMTP_TEST_REQUIRE=1` fails instead of skipping without Docker).

Import a provider to register it: `import _ "github.com/flowdsl/integrations/msgraph"` (the `nodes` package imports all of them), then `mail.Open(ctx, account)` / `calendar.Open(ctx, account)`.

**How `msgraph` keeps the safety rules on Graph:**
- **Stable ids.** Every request asks for immutable ids (`Prefer: IdType="ImmutableId"`), so a message keeps its id when it is moved or sent. Retries can then check whether the move or send already happened.
- **Idempotent writes.**
  - Drafts, forwards and events are stamped with the packet's `idempotencyKey` in a single-value extended property (`msgraph.IdempotencyProperty`). The provider looks for an item with that stamp before creating one.
  - Labels and moves check the current state first.
  - Sends check whether the draft is still a draft.
  - Invitation answers check the current response.
- **New mail from now.** The `mail-new` cursor is a received-time watermark plus the ids seen at that instant. An empty cursor starts from now and reads nothing, so connecting a mailbox never replays its history. We don't use Graph's delta query, because its first call walks the whole folder.
- **No invitations.** `CreateEvent` writes attendees into the event notes rather than the attendee list, because Graph emails every attendee.
- **Availability only.** `FreeBusy` keeps start, end and status. Subjects Graph may return are dropped.
- **The token stays on Graph.** A paging link to any other host is refused, and errors never include the token or query strings.
- **Throttling.** 429/503/504 are retried after `Retry-After`, up to a limit. A 401 surfaces as `connect.ErrNeedsReconnect`.

**How `gmail` keeps the safety rules on the Gmail API:**
- **New mail from the history API.** The cursor is a `historyId`, so a poll reads only what changed. An empty cursor starts from the mailbox's current `historyId`. When Google has expired an old one (404, after about a week), the poll falls back to a search from a minute before the last poll: a message may come twice, never not at all.
- **Labels, not folders.** `mail-label` adds a Gmail label (created if missing). `mail-move` adds the label and takes the message out of the inbox; `Archive` only leaves the inbox, `Inbox` puts it back, `Trash` trashes. Other labels stay.
- **Idempotent writes.** Drafts and forwards get a Message-ID made from the idempotency key; a retry finds the draft (`rfc822msgid:` search) instead of making another. A forward is made as such a draft and then sent, so a retry sends it once. Labels and moves check the message's labels first.
- **Sends.** `Send` checks the draft still exists. When it doesn't, it looks for the sent message by the draft's Message-ID (carried in the draft id): found means a retry after the send; not found is an error, never a second send.
- **Read-only reads.** mail-new and mail-list-recent never touch `UNREAD`.
- **The token stays on the Gmail API host**, and errors never contain it or query strings. 429 and per-user rate limits (403 `rateLimitExceeded` / `userRateLimitExceeded`) are retried after `Retry-After`; a 401 is `connect.ErrNeedsReconnect`.

What `gmail` can't do, also in `connect.Providers["google"].Limits`: reply drafts don't quote the original; forwards attach the original as a `.eml`; polling only (no Pub/Sub push).

Gmail scopes (`oauth.GoogleWorkspace`): `gmail.readonly` for reading, `gmail.modify` for labels and moves, `gmail.compose` for drafts and sends. Draft, send and forward also need `gmail.readonly`: a reply reads the original's thread headers, a forward reads the original, and a retried send looks for the sent message. All three are **restricted** scopes: public use needs Google's app verification and a yearly security assessment (CASA).

**How `gcal` keeps the safety rules on the Google Calendar API:**
- **Availability only.** `FreeBusy` asks `freebusy.query` for the owner's `primary` calendar with the `calendar.freebusy` scope, which can't read events at all. Google answers with busy intervals only; the client keeps start and end, clips them to the asked window and sorts them, so nothing else about the owner's day reaches a flow. Every slot's status is `busy` (Google doesn't say tentative or out of office).
- **The token stays on the Calendar API host**, and errors never contain it. Rate limits (429, 403 `rateLimitExceeded` / `userRateLimitExceeded`) are retried after `Retry-After`. A 401, or a 403 for a scope the token no longer carries (the owner unticked calendar access on Google's consent screen), is `connect.ErrNeedsReconnect`.
- **Not built yet:** `CreateEvent` and `Respond` return `gcal.ErrNotBuilt` (`Respond` still refuses a packet without approval first). `connect.Providers["google"]` offers only `freebusy` on a calendar-account, so a host never binds a flow that needs `write` or `send` to a Google calendar.

Google Calendar scopes (`oauth.GoogleWorkspace`): `calendar.freebusy` for free/busy; `calendar.events` for events and answers once they are built. Both are **sensitive** scopes (not restricted): public use needs Google's app verification, no security assessment.

**How `imapsmtp` keeps the safety rules over IMAP and SMTP:**
- **TLS always.** Ports 993 and 465 use TLS from the first byte; 143, 587 and 25 must offer STARTTLS, and a server that doesn't is refused. Other ports follow the account's `security`. Certificates are verified (a host may add its own CA with `WithRootCAs`).
- **Public servers only, by default.** The dialer checks the address it actually connects to, after DNS, and refuses loopback, private, link-local, carrier-grade NAT and documentation ranges, so an account can't point a host's runner at its own network. `AllowPrivateHosts()` is for tests and self-hosted setups.
- **App passwords.** The password is the account profile's `password`, usually an app password; `Check` logs in to IMAP and SMTP before a host saves the account, and a refused password is `ErrLoginRefused` (which matches `connect.ErrNeedsReconnect`). The password never appears in errors.
- **Cursor.** `UIDVALIDITY` + the last UID handled. If the server renumbers the folder, the next poll falls back to the date of the last poll.
- **Ids survive moves.** A message id carries the folder, `UIDVALIDITY`, UID and the Message-ID header, so a retried label or move finds the message where it went.
- **Read-only reads.** mail-new and mail-list-recent open the folder with EXAMINE and fetch with `BODY.PEEK`: nothing is marked read. Only the text part is downloaded, never attachments.
- **Idempotent writes.** Drafts and forwards get a Message-ID made from the idempotency key; a retry finds the draft in Drafts, or the forward in Sent, instead of making another. Labels are IMAP keywords and check the flags first; moves check where the message is.
- **Sends.** A draft is sent over SMTP, copied to Sent (unless the server's SMTP already put it there), then removed from Drafts. A retry that finds it in Sent doesn't send again.

What `imapsmtp` can't do, also listed in `connect.Providers["imap-smtp"].Limits`:
- No calendar (CalDAV is not built).
- Send and forward need an SMTP server on the account.
- On a server that doesn't allow keywords, a label is a copy of the message in a folder of that name.
- Threads are rebuilt from References / In-Reply-To in the message's folder and Sent.
- Reply drafts don't quote the original. Forwards attach the original as a `.eml` instead of quoting it.
- One retry window remains: if the process stops after the SMTP server accepted a message and before its copy reached Sent, a retry sends it again.
- Polling only, no IMAP IDLE yet.

Graph permissions each operation needs (delegated): `Mail.Read` for reading, `Mail.ReadWrite` for labels, moves and drafts, `Mail.Send` for send and forward, `Calendars.ReadBasic` for free/busy, `Calendars.ReadWrite` for events and answers.

**How `magento` keeps the safety rules on a Magento 2 store:**
- **Read-only.** The client sends GET requests only, and refuses any other method in code. No packet, setting or bug can cancel, refund, ship or change stock through it.
- **The store owner's own Integration.** The owner creates an Integration in the Magento admin (System > Extensions > Integrations), ticks only the read resources, activates it and copies its four keys. Requests are signed with them (OAuth 1.0a, HMAC-SHA256, as Adobe documents for Integration tokens). The tokens don't expire. No Adobe app review or Marketplace listing is involved, so it works on self-hosted Magento Open Source. An account with only an access token is sent as a Bearer token, for stores that allow "OAuth access tokens as standalone Bearer tokens".
- **The order goes only to its owner.** `shop-order-lookup` compares the order's email with the asker's (`shop.SameEmail`: case and surrounding space only, no dot or +tag folding). On a mismatch it returns `email_mismatch` and no order, and the node drops an order a provider returned anyway. A short number ("145" for "000000145") is matched only among the asker's own orders. Where two store views use the same order number, the one with the asker's email is taken.
- **Only what an answer needs.** Order lookups return status, items, totals, store view, currency and tracking. Addresses, phone numbers and payment details are never read into a packet; customer lookups leave out addresses and dates of birth.
- **Public HTTPS only.** `ParseBaseURL` takes `https://` and a domain name only: no IP address, localhost, user name, query or fragment. Requests go through [`egress`](egress): the address is checked after DNS (no loopback, private, link-local, carrier-grade NAT, metadata or documentation ranges), no proxy, and redirects are not followed, so the signed request never reaches another host.
- **Errors.**
  - A 401 that names a resource is `ErrNotAllowed` (`connect.ErrNotAllowed`), with the resource.
  - Any other 401 is `connect.ErrNeedsReconnect`.
  - Magento answers wrong keys as if from a guest, so `Check` reports "nothing allowed" as `ErrNothingAllowed`, which also matches `ErrNeedsReconnect`.
  - 429 and 503 are retried after `Retry-After`.
  - Errors never contain the keys, the signature or the query string.
- **Optional parts degrade, they don't fail.** Without `Magento_Sales::shipment`, orders come with `tracking: not_allowed`. Without `Magento_Catalog::products`, stock comes without names.

ACL resources (`magento.ACL`, written into each shop manifest as `x-scopes.magento`; route resources from `webapi.xml` in magento/magento2 2.4-develop and magento/inventory):

| Resource | For |
|---|---|
| `Magento_Backend::store` | store views (names and codes) |
| `Magento_Sales::actions_view` | orders |
| `Magento_Sales::shipment` | shipments and tracking, optional. Magento has no read-only variant: the same resource allows adding shipments and tracks. The connector never does |
| `Magento_InventoryApi::source` | stock per source (Magento's inventory modules, the default since 2.3) |
| `Magento_Catalog::catalog_inventory` + `Magento_Catalog::products` | stock on stores with the inventory modules off |
| `Magento_Catalog::products` | product names and attributes, optional |
| `Magento_Customer::customer` | customers |

`magento.Check` signs in, reads the store views and tries one small read per resource. A host shows the owner what the Integration allows before saving it, and keeps the allowed resources on the profile. `magento.Capabilities(resources)` turns them into capabilities.

What `magento` can't do, also in `connect.Providers["magento"].Limits`:
- No writes: refunds, credit memos, cancellations and returns are left to the owner in the Magento admin.
- Polling only. Adobe I/O Events and Commerce webhooks are Adobe Commerce only.
- Adobe Commerce as a Cloud Service (SaaS) signs in through Adobe IMS and is not supported.
- Magento records no delivery: `shipped` means the store shipped it.
- Not yet verified against a live store: how Magento checks the signature of nested `searchCriteria[...]` query keys. If a store refuses them, the fallback is the Bearer setting.

**The buyer check for WooCommerce and Shopify** is `shop.FindOrder`, one implementation over a provider's loose searches (a WooCommerce or Shopify search for `1001` also finds `11001`; for `jo@x.com` also `not.jo@x.com`):
- by number, only an order with exactly that number; when it exists under another email, `email_mismatch` and **no order**, and its tracking is never read;
- by email, the asker's newest order among orders whose email is exactly theirs, with `ordersForEmail`;
- a "number" that doesn't look like one (a model may read an instruction as one) is never sent to the shop: `not_found`;
- tracking links are kept only when they are plain https.

Before any provider is asked, the node checks the question's **Reply-To** (`shop.ReplyElsewhere`): a reply goes there first, so a Reply-To that is not the asker's address answers `reply_elsewhere` and nothing is looked up.

**How `woocommerce` keeps the rules:**
- A REST API key with **Read** permission (WooCommerce > Settings > Advanced > REST API), sent in HTTP Basic auth over HTTPS as WooCommerce documents for HTTPS, never in the query string. Only GET requests. WooCommerce can't tell a client a key's permission, so a Read/Write key is not refused; it is never used to change anything.
- Asks only for the fields it reads (`_fields`); the billing email only for the buyer check.
- Order number = id unless a plugin numbers orders: digits are read by id and kept only if the number matches, then the search covers plugin numbers.
- Tracking from the Shipment Tracking extension's `wc-shipment-tracking/v3` route when installed (404: no tracking). No delivery date: WooCommerce doesn't record one.
- The shop's address goes through `egress.StoreURL` and `egress.HTTPClient`: HTTPS, a public host name, no redirects (`egress.RedirectError` says where it pointed, without its query), 4 MiB per answer.

**How `shopify` keeps the rules** (GraphQL Admin API `2026-10`):
- **No Shopify review needed.** The store owner creates an app for their own store in the Dev Dashboard (custom distribution: no approval) with `read_orders` and access to protected customer data (required of new custom apps from 2026-12-10), installs it and gives its client id and secret. The client gets a 24-hour token with the client credentials grant, which works only when app and store are in the same Shopify organization, keeps it in memory and gets a new one once after a 401. A fixed token from a custom app created in the store admin before 2026 also works. Sources: shopify.dev/docs/apps/launch/distribution, …/authentication-authorization/client-credentials-grant, …/api/usage/access-scopes, shopify.dev/changelog (fetched 2026-12-11).
- **Read-only, enforced.** Only GraphQL queries are built, and a token with any `write_` scope is refused (`shop.ErrWriteAccess`), from the grant's `scope` or `currentAppInstallation.accessScopes`.
- `ACCESS_DENIED` (no customer data access) is `ErrCustomerData`, a reconnect with what to do. Without `read_all_orders`, Shopify shows the last 60 days of orders.
- Records delivery: `delivered` when every fulfillment is, with `estimatedDelivery` and `deliveredAt` per shipment.
- Not confirmed against the docs yet: the `FulfillmentTrackingInfo` sub-fields and how `name:` matches the `#`; both forms are asked for and the exact number kept.

What `woocommerce` and `shopify` can't do: stock and customer look-ups (`shop.ErrNotSupported`; `connect.Providers` offers only `orders`); a public Shopify app (one install link for every store) needs Shopify's app review and is not built.

## Connecting accounts (OAuth)

[`oauth`](oauth) is the connect flow behind "Connect your Outlook / Gmail": the authorization code flow with PKCE, code exchange and token refresh. It is provider-neutral and host-neutral, and has no dependencies beyond Go's standard library, so any component can use it: a web connect page, a phone app's backend, a CLI, a test harness. It stores nothing; the host keeps tokens, the verifier and the state.

```go
cfg := &oauth.Config{
    ClientID:    clientID,
    Endpoint:    oauth.Microsoft("common"),       // or oauth.Google(), or any Endpoint{AuthURL, TokenURL}
    RedirectURL: "https://example.com/connect/microsoft/callback",
    Auth:        cert,                            // oauth.Certificate (prod), oauth.ClientSecret (dev), or your own ClientAuth
}
scopes, _ := oauth.MicrosoftGraph.For("flowdsl/mail-new", "flowdsl/mail-label") // least access for these nodes
verifier, _ := oauth.NewVerifier()
state, _ := oauth.NewState()                      // keep both in the person's session
redirect := cfg.AuthCodeURL(state, oauth.Challenge(verifier), scopes, oauth.Param("prompt", "select_account"))
tok, err := cfg.Exchange(ctx, code, verifier)    // on the callback, after checking state
tok, err = cfg.Refresh(ctx, tok.RefreshToken, nil) // rotating refresh tokens are kept up to date
```

- **Client authentication is pluggable** (`ClientAuth`):
  - `Certificate` signs a short-lived RS256 client assertion with the host's private key (RFC 7523, Microsoft's certificate credential), so only the certificate is registered with the provider;
  - `ClientSecret` is for development;
  - implement `ClientAuth` for anything else.
- **Scope tables are data** (`ScopeTable`). `MicrosoftGraph` and `GoogleWorkspace` map every node to the least scopes it needs. `For(nodeIDs...)` adds the base scopes and drops ones a broader scope already covers (e.g. `Mail.Read` under `Mail.ReadWrite`). A test fails if a manifest has no entry. `go run ./cmd/release scopes` writes them to [`scopes.json`](scopes.json), and `npm run build` copies each node's entry into its manifest as `x-scopes`.
- **Errors tell the host what to do:**
  - `errors.Is(err, connect.ErrNeedsReconnect)`: the refresh token is revoked or expired, so the person reconnects;
  - `errors.Is(err, oauth.ErrConsentRequired)`: the organisation needs an administrator's approval, so show the admin path. `oauth.MicrosoftAdminConsentURL` builds the link for their IT;
  - `(*oauth.Error).Temporary()`: try later.

  Error text drops Microsoft's trace lines and never contains tokens.
- **Unverified ID token.** `Token.IDToken` is returned as-is. Read the account's address from the provider's user endpoint (Graph `/me`) instead of trusting unverified claims.

## Credentials stay with the host

Nodes never store tokens or passwords. The host (for example the app that runs your flows) keeps each account profile, encrypted as it sees fit. It gives the node a resolved account at run time through [`connect.Credentials`](connect/connect.go), and refreshes OAuth tokens before handing them over. When a provider rejects an account, the node reports it through `Credentials.Invalid` and the host asks the owner to reconnect.

## Safety rules every provider follows

- **Sends need approval.** `mail-send`, `mail-forward` and `calendar-respond` refuse any packet without an `approval`; the input schemas require it. CI checks this for every node tagged `approval`.
- **Writes are idempotent.** Every write carries an `idempotencyKey`. A retry with the same key never labels, drafts, sends or adds an event twice.
- **The cursor moves after the work.** `mail-new` returns its next cursor, and the host commits it only once the run has handled the messages, so a crash never loses or repeats an email.
- **A reply goes back, not wider.** A `mail-draft` reply (`inReplyTo` set) may leave out `to` and `subject`. Every provider then applies the same rule (`mail.ReplyRecipients`): the original's Reply-To when it has one, else its sender, never its other recipients. The subject becomes "Re: " and the original's. A new message still needs both.
- **Least access.** Free / busy returns availability only. Hosts request the narrowest scopes the flow needs.

## Versions and releases

**Each manifest has its own version** (`version` in `nodes/src/<slug>.yaml`), strict semver. CI compares every changed manifest with the base branch, using the FlowDSL compatibility classes (flowdsl-go `pkg/compat`), and fails if the bump is too small:

| Change to a manifest | Class | Bump while `0.y.z` | Bump from `1.0.0` |
|---|---|---|---|
| A new scope in `x-scopes`, a removed port, a stricter input or looser output packet, a new required setting with no default | breaking | `0.(y+1).0` | major |
| A new optional setting, a new port, a `runtime` change | minor | `0.y.(z+1)` | minor |
| Copy (`name`, `summary`, `description`, `tags`, `icon`…) | patch | `0.y.(z+1)` | patch |

A manifest is never deleted: a flow that locked it could no longer be installed. Deprecate it instead.

**The repository is released by tag** `vMAJOR.MINOR.PATCH` on `main` (this is also the Go module version). The [release workflow](.github/workflows/release.yml):
1. runs the checks;
2. checks that the tag's bump covers the largest manifest change since the previous tag;
3. publishes a GitHub release with every manifest, `scopes.json` and `index.json`.

`index.json` lists each node's id, version, `manifestDigest` (`sha256` of the manifest's canonical JSON) and scopes. A workflow repository resolves a range such as `^0.2.0` from it and locks `github.com/flowdsl/integrations@<tag>`.

```bash
go run ./cmd/release compat -base origin/main      # what CI runs on a pull request
go run ./cmd/release bump -prev v0.1.0 -next v0.2.0
go run ./cmd/release index -tag v0.2.0
```

## Layout

```
nodes/src/*.yaml       manifest sources (edit these)
nodes/*.flowdsl-node.json   built manifests (npm run build)
packets/*.schema.json  packet schemas; _defs.json holds shared parts
profiles/*.schema.json account profile kinds
packet/                Go types for the packets (a test keeps them in sync)
connect/               host contract: Credentials, Cursors, errors
mail/, calendar/, shop/  provider-neutral interfaces; providers register here
nodes/*.go             the node handlers (package nodes, next to the manifests)
msgraph/               Microsoft 365 provider (Graph)
gmail/                 Gmail provider (Gmail API)
gcal/                  Google Calendar provider (Calendar API; free/busy only)
imapsmtp/              any mailbox over IMAP + SMTP
shop/                  provider-neutral shop interface (shop-* nodes)
magento/               Magento Open Source / Adobe Commerce provider (REST, read-only)
egress/                public-address guard for connectors that call an address the owner typed
mail/mailtest/         the conformance suite every mail provider runs
oauth/                 OAuth 2.0 + PKCE connect flow, client auth, scope tables
scripts/               build and validate
cmd/release/           scopes.json, version checks, release index
scopes.json            scope tables as data (generated)
```

## Develop

```bash
npm install
npm run build    # nodes/src + packets → nodes/*.flowdsl-node.json
npm run check    # manifests up to date and valid against the FlowDSL spec
go test ./...    # Go packet types match the schemas; scopes cover every manifest
go run ./cmd/release scopes   # after changing oauth/providers.go, then npm run build
```

`npm run check` looks for the spec at `$FLOWDSL_SPEC`, else at `../spec` (a [flowdsl/spec](https://github.com/flowdsl/spec) checkout next to this one).

To add a node: write `nodes/src/<slug>.yaml`, add any new packet to `packets/` and `packet/packet.go`, then run `npm run build` and `npm run check`.

## License

[Apache-2.0](LICENSE)
