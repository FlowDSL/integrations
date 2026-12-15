# FlowDSL integrations

Shareable [FlowDSL](https://flowdsl.com) nodes for people's own mail and calendar accounts (Microsoft 365 / Outlook, Gmail and Google Calendar, and any mailbox over IMAP + SMTP) and for reading a shop's orders (WooCommerce, Shopify, Magento / Adobe Commerce, PrestaShop) and, for the owner, its open orders, sales, stock, returns and B2B accounts (PrestaShop). Also a Telegram node, to message a chat the owner linked, and Google Sheets nodes that read rows of, and add a row to, a spreadsheet the owner picked, and CRM nodes for a HubSpot account's contacts, companies and open deals, with contact saves and notes after the owner's OK.

Every node is a standard FlowDSL node manifest, so it shows up in FlowDSL Studio's palette and runs in any FlowDSL runtime: in-process in Go (Redelay), or over the FlowDSL `node.proto` gRPC contract.

> **Status: handlers, first provider and OAuth done, not yet tested against a live mailbox.** The node handlers ([`nodes`](nodes)) run every manifest here, and the Microsoft 365 provider ([`msgraph`](msgraph)) does the work on Microsoft Graph. Both are tested against fakes. Until a live Microsoft 365 test passes, every manifest keeps `"published": false` and `x-providers` says `planned`.

## Nodes

| Node | Kind | In → out | What it does |
|---|---|---|---|
| `flowdsl/mail-new` | source | — → `EmailReceived` | New email in a mailbox, polled with a provider cursor |
| `flowdsl/mail-list-recent` | integration | `RecentMailRequested` → `RecentMail` | The newest emails (up to 50), newest first. Moves no cursor and changes nothing: for dry runs |
| `flowdsl/mail-list` | integration | `MailListRequested` → `MailList` | The emails of a time window (up to 50), oldest or newest first, leaving out given labels, with `more`. Moves no cursor and changes nothing: for batches the person starts |
| `flowdsl/mail-get-thread` | integration | `EmailReceived` → `MailThread` | The conversation, with the owner's own messages marked |
| `flowdsl/mail-label` | action | `MailChangeRequested` → `MailChanged` | Label, Outlook category or IMAP keyword |
| `flowdsl/mail-move` | action | `MailChangeRequested` → `MailChanged` | Move to a folder |
| `flowdsl/mail-draft` | action | `DraftRequested` → `DraftSaved` | Save a draft. Never sends |
| `flowdsl/mail-batch` | action | `MailBatchRequested` → `MailBatchDone` | Move (Archive archives), label or save a reply draft for each email of a list, or save a new draft to one address a flow names (compose), each idempotent under the request's key. Never deletes, never sends |
| `flowdsl/mail-send` | action | `DraftApproved` → `MailSent` | Send a saved draft, **only with the owner's approval** |
| `flowdsl/mail-forward` | action | `ForwardApproved` → `MailSent` | Forward, **only with the owner's approval** |
| `flowdsl/calendar-freebusy` | integration | `TimeRange` → `BusySlots` | Busy times only, never titles or attendees |
| `flowdsl/calendar-list-events` | integration | `TimeRange` → `CalendarEvents` | The events of a day or a range (at most 35 days) from the owner's own calendars; private events as times only; descriptions only when asked for |
| `flowdsl/calendar-create-event` | action | `EventApproved` → `EventCreated` | Add to the owner's own calendar and invite the attendees, **only with the owner's approval** |
| `flowdsl/calendar-find-events` | action | `EventGroupsRequested` → `EventsFound` | The events a flow added with these group keys (`groupKey` on create), at most 50 per key, earliest first, each with its `eventKey`. Only events carrying a group stamp are read; never descriptions or guests' addresses |
| `flowdsl/calendar-update-event` | action | `EventUpdateApproved` → `EventUpdated` | Change an event a flow added (found by its `eventKey`): title, times, place, notes, busy or free, **only with the owner's approval**. Never deletes; refuses events with guests |
| `flowdsl/calendar-respond` | action | `EventResponseApproved` → `EventResponded` | Answer an invitation, **only with the owner's approval** |
| `flowdsl/shop-order-lookup` | integration | `OrderLookupRequested` → `OrderLookup` | A customer's order and its tracking, **only when the order's email is the asker's**. Read-only |
| `flowdsl/shop-orders-review` | integration | `ShopReportRequested` → `OrdersToReview` | For the owner: open orders unpaid too long, not shipped in time, payment errors, backorders, on hold. Read-only |
| `flowdsl/shop-stock-low` | integration | `ShopReportRequested` → `LowStock` | For the owner: products and variants at or below their low-stock level. Read-only |
| `flowdsl/shop-sales-summary` | integration | `ShopReportRequested` → `SalesSummary` | For the owner: a period's orders, takings per currency (exact decimals), statuses, best sellers. Read-only |
| `flowdsl/shop-returns-list` | integration | `ShopReportRequested` → `ReturnsToReview` | For the owner: merchandise returns opened or changed; the customer's text is data for the host to screen. Read-only |
| `flowdsl/shop-company-accounts` | integration | `ShopReportRequested` → `CompanyAccounts` | For the owner: new B2B company accounts, and those over their credit limit, overdue or high risk. Read-only |
| `flowdsl/telegram-send` | action | `ChatMessageRequested` → `ChatMessageSent` | Message the Telegram chat the owner linked, as a bot. Plain text, escaped; a long text becomes up to 4 messages |
| `flowdsl/slack-send` | action | `ChatMessageRequested` → `ChatMessageSent` | Post to the Slack chat the owner linked, as the host's app: their direct message with it, or one channel's incoming webhook. Plain text; mentions don't notify |
| `flowdsl/teams-send` | action | `ChatMessageRequested` → `ChatMessageSent` | Post to the Teams channel or group chat the owner linked, **as the owner** (Graph, delegated). Work and school accounts only |
| `flowdsl/shop-invoice-lookup` | integration | `OrderLookupRequested` → `InvoiceLookup` | A customer's invoice details (no PDF, no address), **only for orders whose email is the asker's**. Read-only |
| `flowdsl/shop-shipping-digest` | integration | `ShopReportRequested` → `ShippingDigest` | For the owner: units to pick per product for the orders waiting to ship, and the parcels sent in the period. Read-only |
| `flowdsl/shop-refunds-list` | integration | `ShopReportRequested` → `RefundsToMake` | For the owner: returns received with no refund yet, refund documents still open, and those made in the period. Never refunds |
| `flowdsl/shop-slow-movers` | integration | `ShopReportRequested` → `SlowMovers` | For the owner: plenty in stock, few sales in the period, highest value first. Read-only |
| `flowdsl/shop-catalog-gaps` | integration | `ShopReportRequested` → `CatalogGaps` | For the owner: products missing a description, image, weight, price or SEO text, per store view. Read-only |
| `flowdsl/shop-coupon-check` | integration | `ShopReportRequested` → `CouponReport` | For the owner: coupons used more than expected, by new accounts, above a discount or near their limit. Read-only |
| `flowdsl/shop-carts-left` | integration | `ShopReportRequested` → `CartsLeft` | For the owner: carts left without an order, with value; never who the shopper is. Read-only |
| `flowdsl/shop-order-pace` | integration | `ShopReportRequested` → `OrderPace` | For the owner: orders in the last hours against the same hours in past weeks (stopped, low, spike). Read-only |
| `flowdsl/shop-risky-orders` | integration | `ShopReportRequested` → `RiskyOrders` | For the owner: open orders the shop flagged (payment review, suspected fraud) or the owner's rules find unusual (first order, high value, countries differ). Countries only, no name or address. Read-only |
| `flowdsl/shop-product-texts` | integration | `ProductsRequested` → `ProductTexts` | Products' name, descriptions and SEO fields in one store view, with short text attributes. Read-only |
| `flowdsl/shop-product-images` | integration | `ProductsRequested` → `ProductImages` | Products' images with their alt text, roles and address. Read-only |
| `flowdsl/shop-prices-read` | integration | `PricesRequested` → `Prices` | Products' prices and special prices. Read-only |
| `flowdsl/shop-order-cancel` | action | `OrderCancelApproved` → `OrderCancelResult` | Cancels a customer's own order after the owner's OK; refuses paid or shipped orders (a refund is made by hand). Requires approval |
| `flowdsl/shop-order-hold` | action | `OrderHoldApproved` → `OrderHoldResult` | Puts an order on hold after the owner's OK. Requires approval |
| `flowdsl/shop-product-texts-update` | action | `ProductTextsApproved` → `ProductTextsSaved` | Saves a product's texts in one store view after the owner's OK, only if they are still what the owner saw. Requires approval |
| `flowdsl/shop-image-alt-update` | action | `ImageAltApproved` → `ImageAltSaved` | Saves images' alt text after the owner's OK, only if it is still what the owner saw. Requires approval |
| `flowdsl/shop-prices-update` | action | `PriceChangesApproved` → `PricesUpdated` | Saves base and special prices after the owner's OK; if any price changed since, nothing is saved. Requires approval |
| `flowdsl/billing-invoices` | integration | `InvoicesRequested` → `Invoices` | Open or overdue invoices (past the due date, or an automatic payment failed), or one customer's; what is still to pay per currency. Read-only |
| `flowdsl/billing-customer-find` | integration | `CustomerFindRequested` → `CustomersFound` | The customers with exactly one email address (letter case aside): found, several or not_found. Read-only |
| `flowdsl/billing-payments-recent` | integration | `PaymentsRequested` → `Payments` | One customer's payments since a time: amount, refunded, status, disputed. No card details. Read-only |
| `flowdsl/billing-refunds-list` | integration | `BillingPeriodRequested` → `Refunds` | Refunds made in the period, those needing attention, succeeded ones per currency. Never refunds |
| `flowdsl/billing-payment-failures` | integration | `BillingPeriodRequested` → `PaymentFailures` | Payments that failed (reported once, in the hour of the first failure) and have not succeeded since: why in plain categories, the customer, and a renewal's invoice. Never retries or charges |
| `flowdsl/billing-disputes-open` | integration | `BillingPeriodRequested` → `OpenDisputes` | Open disputes, soonest answer-by first. Never the evidence. Never answers |
| `flowdsl/accounting-invoices` | integration | `AccountingInvoicesRequested` → `AccountingInvoices` | Sales invoices overdue (plus grace days), open or any, or one contact's, with the customer's email; what is still due per currency. Read-only |
| `flowdsl/accounting-bills` | integration | `AccountingBillsRequested` → `AccountingBills` | Bills due soon, overdue, open or any, or one supplier's; what is still to pay per currency. Read-only |
| `flowdsl/accounting-contact-find` | integration | `AccountingContactFindRequested` → `AccountingContactsFound` | The active contacts with exactly one email address (letter case aside): found, several or not_found. Read-only |
| `flowdsl/accounting-payments` | integration | `AccountingPaymentsRequested` → `AccountingPayments` | Payments received or made in a period, newest first, total per currency. Read-only |
| `flowdsl/sheets-read-rows` | integration | `SheetRowsRequested` → `SheetRows` | Up to 1,000 rows of one sheet of a spreadsheet the owner picked, as shown (never formulas), header row apart. Read-only |
| `flowdsl/sheets-append-row` | action | `SheetRowRequested` → `SheetRowAdded` | Adds one row after the sheet's table; text stays text (never a formula); with a key column, never the same key twice. Never changes or deletes a row |
| `flowdsl/crm-contact-find` | integration | `ContactLookupRequested` → `ContactLookup` | One CRM contact by exact email: names, company, job title, stages. Never phone, address, notes or custom fields. Read-only |
| `flowdsl/crm-company-find` | integration | `CompanyLookupRequested` → `CompanyLookup` | CRM companies by web domain (or an email's domain); never a personal mail domain. Read-only |
| `flowdsl/crm-open-deals` | integration | `OpenDealsRequested` → `OpenDeals` | A contact's deals that are not closed: name, stage, amount, close date. Read-only |
| `flowdsl/crm-contact-save` | action | `ContactSaveApproved` → `ContactSaved` | Creates a contact, or fills in or changes the fields the owner saw; never clears, deletes or merges. Requires approval |
| `flowdsl/crm-note-add` | action | `NoteApproved` → `NoteAdded` | Adds a plain-text note to a contact or deal, once (a reference in the note). Requires approval |
| `flowdsl/file-new` | source | — → `FileAdded` | Each new file in one folder of an SFTP server or S3-compatible bucket, oldest first, once settled (minAgeSec); cursor committed by the host after the runs |
| `flowdsl/file-read` | action | `FileReadRequested` → `FileRead` | One file inside the connected folder, as text or base64, at most 1 MiB; links and paths leading out are refused. Read-only |
| `flowdsl/file-save` | action | `FileSaveRequested` → `FileSaved` | Adds a new file the flow made to the folder its settings name; never replaces a file (same content on a retry: already) |
| `flowdsl/file-write` | action | `FileWriteApproved` → `FileWritten` | Writes a file anywhere in the connected folder, replacing one only when the OK says so. Requires approval |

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
| Permission scopes per provider: `x-scopes` ([spec](https://github.com/flowdsl/spec/blob/main/docs/reference/revisions.md#66-node-manifests)) | generated from the Go scope tables (`oauth/providers.go` → `scopes.json` → each manifest), so a tool that doesn't run Go sees what a node needs |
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
- **Approval comes first.** `mail-send`, `mail-forward`, `calendar-create-event`, `calendar-update-event` and `calendar-respond` check the packet's `approval` before resolving the account. A packet without one never reaches the host's vault or the mailbox.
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
| Google Calendar | [`gcal`](gcal) | — | free/busy; add and change events pending Google's review | `FreeBusy`, `CreateEvent`, `FindEvents` and `UpdateEvent` done, tested against a fake Calendar API; adding, finding and changing events are offered only after Google approves `calendar.events` (`ProviderInfo.Pending`); answering invitations not built; no live calendar test yet |
| IMAP + SMTP | [`imapsmtp`](imapsmtp) | ✓ | — | library done, passes the conformance suite against a real IMAPS/SMTPS server (GreenMail in a throwaway container); no live provider test yet |
| WooCommerce | [`woocommerce`](woocommerce) | — | — | shop (orders): tested against made-up answers in the REST API's shape; no live shop test yet |
| Shopify | [`shopify`](shopify) | — | — | shop (orders): tested against made-up GraphQL answers; no live store test yet |
| Magento Open Source / Adobe Commerce | [`magento`](magento) | — | — | shop (orders); stock and customers read by the package for owner flows: tested against a fake store built from Magento's documented service contracts; no live store test yet |
| PrestaShop | [`prestashop`](prestashop) | — | — | shop (orders), the owner's reports, and store writes after the owner's OK (cancel, product texts, prices and customer-group prices; no hold or alt text): tested against a fake Webservice serving made-up data with PrestaShop's list and write rules; no live shop test yet |
| Telegram | [`telegram`](telegram) | chat (`chat-account`) | — | Bot API client and `telegram-send`, tested against a fake Bot API server; no live bot test yet |
| HubSpot | [`hubspot`](hubspot) | — | — | CRM (`crm-account`): contacts, companies, open deals, contact saves and notes after the owner's OK; tested against a fake CRM API built from HubSpot's docs; no live account test yet |
| Slack | [`slack`](slack) | chat (`chat-account`) | — | install (OAuth v2), chat.postMessage, incoming webhooks, auth.revoke, event signatures, and `slack-send`: tested against a fake Slack server; no live workspace test yet |
| Microsoft Teams | [`msgraph`](msgraph) | chat (`chat-account` on a Microsoft 365 account) | — | joined teams, channels, group chats, posting as the person, and `teams-send`: tested against a fake Graph server; offered with `WithPending` (the host's publisher verification); no live tenant test yet |
| Google Sheets | [`sheets`](sheets) | — | — | spreadsheet (`spreadsheet-account`, `drive.file`): read rows and add a row, tested against a fake Sheets API; pending (`ProviderInfo.Pending`) until a host turns it on; no live spreadsheet test yet |
| SFTP server | [`sftp`](sftp) | — | — | file store (`file-store`): list, read, save and write, tested against a real OpenSSH server in a throwaway container; pending until a host turns it on; no live server test yet |
| S3-compatible storage | [`s3`](s3) | — | — | file store (`file-store`): list, read, save and write, signed with Signature Version 4 (checked against Amazon's published examples), tested against MinIO and rclone's S3 server in throwaway containers; pending until a host turns it on; no test against Amazon S3 or another hosted service yet |

### Capabilities: one account, many flows

A flow doesn't name a provider. It asks for an account of a **profile kind** with a set of **capabilities** (in coded's marketplace profile, `x-marketplace.connections.<name>: {profileKind: mail-account, needs: [read, label, draft]}`). Any of the owner's accounts whose provider offers that kind and those capabilities can be bound, and one account can serve every flow that asks for its kind.

[`connect/capabilities.go`](connect/capabilities.go) holds this as data, so a host can check a binding without importing a provider:

| Capability | Kind | Nodes |
|---|---|---|
| `read` | mail-account | mail-new, mail-list-recent, mail-list, mail-get-thread |
| `label` | mail-account | mail-label |
| `move` | mail-account | mail-move, mail-batch (a flow whose batch labels or drafts also declares `label` and `draft`) |
| `draft` | mail-account | mail-draft |
| `send` | mail-account | mail-send, mail-forward (always with the owner's approval) |
| `freebusy` | calendar-account | calendar-freebusy |
| `write` | calendar-account | calendar-create-event, calendar-update-event (with approval), calendar-find-events (only events a flow made, for a flow that changes them) |
| `events` | calendar-account | calendar-list-events (own calendars, read only) |
| `send` | calendar-account | calendar-respond (with approval) |
| `orders` | shop-account | shop-order-lookup, shop-invoice-lookup (read-only) |
| `reports` | shop-account | the owner's reads (shop-orders-review … shop-order-pace, shop-risky-orders, shop-product-texts, shop-product-images) |
| `prices` | shop-account | shop-prices-read (read-only) |
| `orders-write` | shop-account | shop-order-cancel, shop-order-hold (with approval; never refunds) |
| `products-write` | shop-account | shop-product-texts-update, shop-image-alt-update (with approval) |
| `prices-write` | shop-account | shop-prices-update (with approval) |
| `notify` | chat-account | telegram-send (speaks as the bot), slack-send (speaks as the app), teams-send (speaks **as the owner**), each to the chat the owner linked |
| `rows` | spreadsheet-account | sheets-read-rows (read-only; pending on Google) |
| `rows-append` | spreadsheet-account | sheets-append-row (adds rows, never changes one; pending on Google) |
| `contacts` | crm-account | crm-contact-find (read-only) |
| `companies` | crm-account | crm-company-find (read-only) |
| `deals` | crm-account | crm-open-deals (read-only) |
| `contacts-write` | crm-account | crm-contact-save (with approval; never deletes or merges) |
| `notes-write` | crm-account | crm-note-add (with approval) |
| `list` | file-store | file-new (lists one folder; pending) |
| `read` | file-store | file-read (read-only; pending) |
| `save` | file-store | file-save (new files in the folder the flow's settings name, never replaces one; pending) |
| `write` | file-store | file-write (with approval; may replace a file when the OK says so; pending) |
| `billing` | billing-account | billing-invoices, billing-customer-find, billing-payments-recent, billing-refunds-list, billing-disputes-open, billing-payment-failures (read-only; there is no billing write) |
| `invoices` | accounting-account | accounting-invoices (read-only; pending on Xero) |
| `bills` | accounting-account | accounting-bills (read-only; pending on Xero) |
| `contacts` | accounting-account | accounting-contact-find (read-only; pending on Xero) |
| `payments` | accounting-account | accounting-payments (read-only; pending on Xero; there is no accounting write) |

- `connect.NodeNeeds` maps each node to its kind and capability; `connect.NodeProviders` names the providers of a node only some run (the chat nodes), and `connect.Implements(provider, node)` checks it.
- `connect.NeedsFor(nodeIDs...)` gives what a flow's nodes need.
- `connect.Providers[name].Offers` lists what each provider offers per kind, and `Limits` says in plain words what it does differently or can't do. `Covers(kind, needs)` returns what's missing.
- `Pending` lists what is built but not offered until a host turns it on: `WithPending()` turns on all of it, `WithPendingFor(kind, caps...)` only the named ones (e.g. Google Sheets without adding Google Calendar events).

For OAuth providers, what an account can do also depends on the scopes it granted: the scope tables in [`oauth`](oauth) say which scopes each node needs.

### Conformance suite

[`mail/mailtest`](mail/mailtest) is one suite every mail provider runs against its own fake or a throwaway server. It checks the rules the nodes rely on:

- mail-new starts from now, returns oldest first, never repeats after a committed cursor, and re-delivers after an uncommitted one;
- mail-list-recent is newest first and moves nothing;
- mail-list keeps its window (after inclusive, before exclusive), its order and its label exclusions, and moves nothing;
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
- **Invitations only after approval.** `CreateEvent` refuses a packet without the owner's approval before calling Graph, then puts the attendees on the event, and Outlook emails each of them an invitation from the owner. A retry finds the stamped event in the target calendar first, so nobody is invited twice. A timed event is sent as the wall-clock time in its `timeZone` (Graph takes IANA names); an all-day event as `isAllDay` with midnight-to-midnight in that zone.
- **Finding and changing a flow's events.** `CreateEvent` stamps a `groupKey` as a second extended property (`msgraph.GroupProperty`, same namespace). `FindEvents` asks only for events carrying that stamp (`$filter` on it, `$expand` of the two stamps, no body), checks the stamp again on each answer, and reports each event's idempotency stamp as `eventKey`; all-day days are named in the event's own zone (`originalStartTimeZone` when it is an IANA name). `UpdateEvent` finds the event by its idempotency stamp, refuses one with guests, and PATCHes subject, body, start, end, `isAllDay`, location and `showAs`; it never sends attendees and never deletes. Graph never returns deleted events.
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

What `gmail` can't do, also in `connect.Providers["google"].Limits`: reply drafts don't quote the original; forwards attach the original as a `.eml`.

**Push.** `gmail.Client` also implements `mail.Pusher`: `Watch` (`users.watch` on the folder's label, topic `projects/<p>/topics/<t>`; the host renews it daily, `gmail.WatchRenewEvery`) and `Unwatch` (`users.stop`). `gmail.ParsePush` reads the Pub/Sub push request into `{emailAddress, historyId}`. A push only wakes the host's poll; it carries no mail, and how the poll reads mail is unchanged. The host authenticates the push request, maps the address to its installations and keeps a slower poll as the safety net. Gmail publishes from `gmail-api-push@system.gserviceaccount.com`, which needs the Pub/Sub Publisher role on the topic.

**Reading a draft back.** `gmail`, `msgraph` and `imapsmtp` also implement the optional `mail.DraftReader`: `ReadDraft(ctx, draftID)` returns the draft `Draft` saved as it is in the mailbox now (`mail.DraftNow`: recipient addresses, subject, plain text cut at `mail.MaxDraftText` bytes), including edits the person made in their own mail client, for an approval screen that shows what will be sent. A draft that was sent, deleted or moved out of Drafts is `mail.ErrDraftGone`. It is a read and changes nothing; it needs no scope beyond what `mail-draft` and `mail-send` already ask for (Gmail `drafts.get`; Graph `Mail.Read`). It is not a node.

Gmail scopes (`oauth.GoogleWorkspace`): `gmail.readonly` for reading, `gmail.modify` for labels and moves, `gmail.compose` for drafts and sends. Draft, send and forward also need `gmail.readonly`: a reply reads the original's thread headers, a forward reads the original, and a retried send looks for the sent message. All three are **restricted** scopes: public use needs Google's app verification and a yearly security assessment (CASA).

**How `gcal` keeps the safety rules on the Google Calendar API:**
- **Availability only.** `FreeBusy` asks `freebusy.query` for the owner's `primary` calendar with the `calendar.freebusy` scope, which can't read events at all. Google answers with busy intervals only; the client keeps start and end, clips them to the asked window and sorts them, so nothing else about the owner's day reaches a flow. Every slot's status is `busy` (Google doesn't say tentative or out of office).
- **The token stays on the Calendar API host**, and errors never contain it. Rate limits (429, 403 `rateLimitExceeded` / `userRateLimitExceeded`) are retried after `Retry-After`. A 401, or a 403 for a scope the token no longer carries (the owner unticked calendar access on Google's consent screen), is `connect.ErrNeedsReconnect`.
- **Adding events** (`CreateEvent`, `events.insert`, `calendar.events` scope) refuses a packet without the owner's approval before calling Google. The event id is derived from the idempotency key (`gcal.EventID`), so a retry after a lost answer gets 409 from Google and returns the first event: nobody is invited twice. The key is also stored as a private extended property, and a 409 for an event without it is an error, never reported as ours. Attendees get Google's invitation (`sendUpdates=all`; `none` without attendees); the owner and duplicates are dropped, and an event invites at most 50 people.
- **Pending Google's review.** `calendar.events` is a sensitive scope Google reviews separately. `connect.Providers["google"]` lists `write` on a calendar-account under `Pending`, not `Offers`, so a host binds a flow that adds events to a Google calendar only after it opts in with `ProviderInfo.WithPending()`. The scope is asked for only by an installation that uses `calendar-create-event` (`oauth.GoogleWorkspace`, per node), never at sign-in.
- **Reading events** (`ListEvents`, `events.list` with `singleEvents`, `calendar.events.readonly` scope) reads only calendars the owner owns: `events.list` says the caller's `accessRole`, and anything but `owner` is refused (`calendar.NotOwnedError`) before an event is returned. "All my calendars" (`allOwnedCalendars`) needs `calendar.calendarlist.readonly` and is not built for Google (`gcal.ErrNoCalendarList`): name the calendars. `calendar.events.readonly` rather than the narrower `calendar.events.owned.readonly` because Google's Calendar MCP `list_events` tool accepts the first and not the second. Like `write`, `events` is `Pending` on Google until Google reviews the scope.
- **Finding and changing a flow's events** (`FindEvents`, `UpdateEvent`, `calendar.events` scope, Pending like `write`). `CreateEvent` stamps a `groupKey` as a second private extended property (`flowdslGroupKey`). `FindEvents` uses `events.list` with `privateExtendedProperty=flowdslGroupKey=<key>` and `showDeleted`, so events no flow made are never read and an event the owner deleted comes back as `removed`; the stamp is checked again on each answer. `UpdateEvent` reads the event `gcal.EventID` names for the key, checks its stamp, treats a deleted one as not found, refuses one with guests, and PATCHes summary, description, start, end (dates or date-times), location and transparency with `sendUpdates=none`; it never sends attendees and never deletes.
- **REST, not Google's Calendar MCP server.** Its `create_event` tool takes no event id and no private properties, so a retry could not find the first try's event and would invite everyone twice. An MCP transport behind `calendar.Calendar` needs its own way to stay idempotent before `CreateEvent` moves there.
- **Not built yet:** `Respond` returns `gcal.ErrNotBuilt` (it still refuses a packet without approval first). Google offers no `send` on a calendar-account.

Google Calendar scopes (`oauth.GoogleWorkspace`): `calendar.freebusy` for free/busy; `calendar.events.readonly` for reading events; `calendar.events` for adding, finding and changing a flow's events (and answers once built; it covers reading too). Both are **sensitive** scopes (not restricted): public use needs Google's app verification, no security assessment.

**Time zones, both calendar providers** (`calendar.TimesOf`): `start` and `end` are instants, so a timed event never moves when a time zone or a daylight-saving change is involved; `timeZone` (an IANA name) only says how the event is shown. An all-day event (`allDay`) is whole days in `timeZone`, which it requires: `start` and `end` must be the first instant of a day there (`end` exclusive), and the provider gets dates, so a 23- or 25-hour day is still one day. Recurring events are not supported.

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
- Threads are rebuilt from References / In-Reply-To in the message's folder, Sent and the Inbox, so the thread of an email you sent holds the answers to it.
- Reply drafts don't quote the original. Forwards attach the original as a `.eml` instead of quoting it.
- One retry window remains: if the process stops after the SMTP server accepted a message and before its copy reached Sent, a retry sends it again.
- Polling only, no IMAP IDLE yet.

Graph permissions each operation needs (delegated): `Mail.Read` for reading, `Mail.ReadWrite` for labels, moves and drafts, `Mail.Send` for send and forward, `Calendars.ReadBasic` for free/busy, `Calendars.ReadWrite` for events and answers.

### Shops: read-only order lookup

[`shop`](shop) is the provider-neutral interface (`shop.Open`, `OrdersByNumber`, `OrdersByEmail`, `Track`) and **the buyer check every provider shares**, `shop.Lookup`:
- a question whose Reply-To is another address gets no lookup at all (`reply_elsewhere`): an answer goes to Reply-To first;
- by number, the order must have exactly that number and its email must be the asker's, else `email_mismatch` with **no order in the output**, not even its status;
- by email, only orders whose email is exactly the asker's (shop searches are loose: a search for `jo@x.com` can find `not.jo@x.com`);
- a "number" that is not an order number (a model may read anything from an email) is dropped, and the lookup goes by email;
- the output never holds the customer's address, phone, payment or notes; tracking links must be plain http(s).

[`shop/shoptest`](shop/shoptest) is an in-memory shop with loose searches, for hosts' tests.

Providers, all read-only and all behind [`egress`](egress):
- **`woocommerce`**: wc/v3 REST API with a key the owner makes with **Read** permission, sent in HTTP Basic auth over HTTPS (never in the query string). Only GET requests. Asks for the fields it reads (`_fields`), the billing email only for the buyer check. Order number = id unless a plugin numbers orders; both are handled. Tracking from the Shipment Tracking extension's `wc-shipment-tracking/v3` route when installed, else none.
- **`shopify`**: GraphQL Admin API `2026-10`. The store owner creates an app for their own store in the Dev Dashboard (custom distribution: no Shopify review), with `read_orders` and access to customer data; the client gets a 24-hour token with the client credentials grant and keeps it in memory. A fixed token from a custom app made in the store admin before 2026 also works. Only queries are sent, and **a token with any `write_` scope is refused** (`shop.ErrWriteAccess`). Without `read_all_orders`, Shopify shows the last 60 days of orders.

- **`magento`**: Magento 2.4 REST API (Magento Open Source, Adobe Commerce on-premises and on cloud infrastructure).
  - **Access.** The store owner creates an **Integration** in the Magento admin (System > Extensions > Integrations), sets Resource Access to Custom and ticks only read resources. No Adobe review or Marketplace listing is involved. Its four keys sign every request with OAuth 1.0a HMAC-SHA256 in the `Authorization` header: `APIKey`, `APISecret`, `AccessToken` and `TokenSecret`, the last new in `connect.Account`. An account with only an `AccessToken` is sent as a Bearer token, for stores that allow that.
  - **Reads are GET.** `call` refuses anything else. Writes go only through `send`, which knows a fixed list of routes (`writeRoutes`, below); a refund, invoice, shipment, customer or any other route is refused before a request leaves.
  - **Order lookup.** `OrdersByNumber` searches `increment_id`; two store views can share a number, and `shop.Lookup` keeps the asker's. `OrdersByEmail` searches `customer_email`, newest first. `Track` reads `/V1/shipments` by order. Magento pads numbers (`000000145`), so a short number finds nothing rather than a guessed order.
  - **Permissions.** Magento's ACL has no read-only shipment permission: `Magento_Sales::shipment` also allows adding shipments. Without it, `Track` leaves the order without tracking. A 401 naming a resource is `magento.ErrNotAllowed`. Magento answers wrong keys as if from a guest, so `Check` reports "nothing allowed" as `ErrNothingAllowed`, which matches `connect.ErrNeedsReconnect`.
  - **Owner reads.** The client is a `shopops.Reports`, so the shared `shop-*` report nodes work for Magento:
    - `OpenOrders` and `OrdersPlaced` read `/V1/orders`.
    - `LowStock` reads stock per source (`/V1/inventory/source-items`), else the single stock. The owner's level is the threshold: Magento's own levels aren't exposed per item. A product low in a non-default source names the source as its variant.
    - `Returns` reads Adobe Commerce's returns (`/V1/returns`). Open Source: `ErrNotSupported`.
    - `CompanyAccounts` reads Adobe Commerce B2B companies and company credit (`/V1/company/`, `/V1/companyCredits/`). What a company owes is its limit minus `available_limit`. Without B2B: `ErrNotSupported`.
    - The RMA and B2B field names follow Adobe's REST docs and are to be confirmed on an Adobe Commerce store.
    - `StockAtOrBelow` (with attributes and sources) and `Customer` are package methods.
  - **Store writes (wave 3), each after the owner's OK** (routes and resources from `webapi.xml`, 2.4-develop, read 2026-12-12):
    - cancel `POST /V1/orders/:id/cancel` (`Magento_Sales::cancel`; Magento's own `canCancel()` still decides) and hold `POST /V1/orders/:id/hold` (`Magento_Sales::hold`);
    - product texts `PUT /V1/products/:sku` with the changed values only (`Magento_Catalog::products`, the same resource that reads products);
    - image alt text `PUT /V1/products/:sku/media/:entryId`, the entry sent back whole with a new label (`Magento_Catalog::catalog`, not `::products`);
    - prices `POST /V1/products/base-prices` and `/V1/products/special-price` at store id 0 (`Magento_Catalog::catalog`), read with the `-information` routes, POSTs that change nothing.
    - Texts and labels are read and saved in one scope: a store view's code, or `all` for the values every store view shares. Magento treats a path without a code as the default store view, so a write always names one.
    - `Check` does not try writes; a write the Integration may not make fails with `ErrNotAllowed` naming the resource. To confirm on a demo store: whether a store-view save copies other values to that view, how the price routes word their refusals, and special-price dates on Adobe Commerce (content staging).
  - **Connect check.** `Check` reads the store views and tries one small read per resource, so a host shows what the Integration allows before saving it. `magento.Res*` names each resource, with its route's `webapi.xml` source.
  - **Not supported.** Adobe Commerce as a Cloud Service (SaaS) signs in through Adobe IMS. Adobe I/O Events and Commerce webhooks are Adobe Commerce only, so stores are polled.

### Owner's reports (shopops)

[`shopops`](shopops) is the provider-neutral side of the owner's own reads: a provider's shop also implements `shopops.Reports` (`OpenOrders`, `LowStock`, `OrdersPlaced`, `Returns`, `CompanyAccounts`), and the rules live in `shopops` so every shop answers alike: which open orders need the owner (`Review`), takings added up exactly per currency over valid orders (`Sales`), a B2B account's unpaid total against its credit limit and payment days (`Credit`; not worked out across currencies). These reads go to the shop's owner, never to a customer, and carry no customer address, phone or payment details.

### Store writes (shopops writes.go)

The writes a provider may offer, each with its interface (`OrderActions`, `ProductEdits`, `PriceEdits`; `RiskReads` for the risky-orders read) and the rules in `shopops`:
- **Approval first.** The write nodes refuse a packet without the owner's `approval` or an `idempotencyKey` before they resolve the account; the component set marks them `EffectActsAsPerson`, so a host's gate requires an approval step before them.
- **Money never moves.** `CancelOrder` refuses an invoiced (paid), shipped, finished, held or payment-review order with that reason; a refund is made by hand.
- **The buyer check.** A customer's cancellation is kept only when the order's email is the asker's; two orders sharing a number are refused.
- **Compare before saving.** Texts, alt text and prices carry what the owner saw (`was`). The write reads again first; if anything changed since, it saves nothing and answers `conflict` (prices: `conflicts`). Values already at the new one are `unchanged`, so a retried run changes nothing twice.

### CRM (crm, HubSpot)

[`crm`](crm) is the provider-neutral side of the CRM nodes (`crm.CRM`, registered per provider like shops), and its rules hold whichever CRM it is:
- **Few named fields.** A contact's names, company, job title and stages; a company's name, domain and industry; a deal's name, stage, amount and close date. Never phone numbers, addresses, notes, emails, files, custom or sensitive properties. Every text a CRM returns was typed by someone else: flows treat it as untrusted.
- **Exact matches.** A contact by its exact email (a contact whose own email differs is dropped); companies by their exact web domain. A personal mail domain (gmail.com, …) is never looked up.
- **Approval first.** The write nodes refuse a packet without the owner's `approval` or an `idempotencyKey` before they resolve the account; the component set marks them `EffectActsAsPerson`.
- **Compare before saving.** `SaveContact` changes a field only when the CRM still holds what the owner saw (`was`); a field the owner did not see is only filled in when empty. Otherwise `conflict`, and nothing is saved. A value is never cleared.
- **Once.** A contact already holding the values is `unchanged`; a create that meets an existing contact (409) reads it and goes on as an update. A note carries a reference made from the idempotency key (`crm.NoteRef`) on its last line, and `AddNote` looks for it on the contact (or deal) first: `already`.

**`hubspot`**: HubSpot's CRM API with a key the owner makes in their own account and pastes: a service key (Development > Keys > Service keys) or a private app token made before HubSpot stopped new private apps (2026-10-26), sent as a Bearer token through `egress.Client`. `hubspot.Scopes` lists the scopes per node (each manifest's `x-key-scopes`); `Check` reads the account id and hosting region (`/account-info/v3/details`) and, for a private app token, its scopes, and refuses a key with any scope the nodes never use (`ErrTooMuchAccess`). Contacts are read directly by the email property (consistent right after a create); companies by search on `domain`; deals through the contact's v4 associations, a batch read and the deal pipelines (which stages are closed). Notes are HTML-escaped plain text with `hs_timestamp`, attached in the create request (types 202 and 214). A 401 or a 403 `MISSING_SCOPES` wraps `connect.ErrNeedsReconnect` and names the missing scopes; a 429 for the ten-second or per-second limit is waited out once (up to 2 s), the daily one is not; errors never carry the key or HubSpot's message. Unconfirmed until a live test: the token-info endpoint for service keys, the API address for EU-hosted accounts (HubSpot's examples use api.hubapi.com everywhere; `Account.APIURL` can replace it), and whether a note on a deal needs `crm.objects.deals.write`. Sources (read 2026-12-13): developers.hubspot.com changelog (legacy private app creation sunset), account-service-keys, scopes, crm-contacts-v3, crm-notes-v3, crm-associations-v4, crm-pipelines-v3, search, error-handling, api/usage-details.

### PrestaShop

**`prestashop`**: the Webservice (PrestaShop 1.7.8, 8 and 9), with a key the owner makes in Advanced Parameters > Webservice, sent as the HTTP Basic user name with an empty password over HTTPS (never `ws_key` in the query string). Reads are GET; only the store writes below send anything else. JSON answers (`output_format=JSON`); `Check` reads the key's resource list as XML, says which resources it may read (`Access.Missing`) and which it could change (`Access.Writable`). `prestashop.Needs` lists the resources per node. Without friendly URLs the client switches to `/webservice/dispatcher.php`. Values that hold filter syntax (`[ ] | , % !`) are never sent. A multistore account reads one shop (`id_shop`), never `all`. Dates are read in the account's `TimeZone` (PrestaShop's carry none). Order states, return states and risk levels a fresh install numbers 1… are recognised by id; other order states by their paid/shipped flags. `order_returns` is in PrestaShop's source but not in every version's docs: without it the returns list says `supported: false`. Sources (read 2026-12-11): devdocs.prestashop-project.org/9/webservice/ and `classes/webservice/WebserviceRequest.php`.

- **Store writes (wave 3), each after the owner's OK** (`writes.go`; PrestaShop's source, develop and 8.2.x, read 2026-12-13; none confirmed on a live shop yet):
  - Bodies are XML; the Webservice parses no other input. Products and specific prices are changed with **PATCH** (PrestaShop 8.0+), which sets only the fields and languages sent; PUT would empty every field left out. On 1.7.8 the text and price writes answer `ErrNotSupported`.
  - **Cancel:** `POST order_histories` to the state whose e-mail template is `order_canceled` (found by template, not by id; none or several: `ErrNoCancelState`). Never `sendemail=1`, so the shop does not e-mail the customer; the flow replies. PrestaShop puts the stock back itself. A paid (paid state or invoice number), shipped, delivered or refunded order is refused by the shopops rules first. `current_state` on `orders` is never written: it always e-mails the customer.
  - **Hold:** not offered: core PrestaShop has no on-hold state.
  - **Risky orders:** core has no payment-review or fraud flag, so only the owner's rules list an order. Value in the default currency is the total divided by the order's `conversion_rate`. Countries come from the two addresses' `id_country` only, when the key may read `addresses` and `countries`; otherwise they are left out.
  - **Product texts:** a SKU is a product's `reference` (several products with one reference: unknown). `storeView` is a language's ISO code (`en`, `fr`, read from `languages`); empty is the client's language or the product's lowest language id. Reads are XML (`display=full`), where every language carries its id. `meta_keywords` exists up to 8.x; on 9 a change to it answers `ErrNotSupported`.
  - **Image alt text:** not offered: the image routes' legend is documented only in a docblock.
  - **Prices:** the product's own `price` (before tax, default currency, per shop with `id_shop`), and plain special prices: a fixed price for everyone from one unit with both dates, in this shop or all. A special price with the same dates is PATCHed, otherwise one is added. A **price list** is a customer group's id (B2B; checked against `groups`): its price is the group's undated fixed price for the product (empty when it has none), its specials the group's dated fixed prices, and a change PATCHes that row or adds one for the group; the product's own price is untouched. A product where the group also has a discount (a reduction, or price -1) is listed in `failed`: which row a buyer would pay is then PrestaShop's choice. Where this shop has its own row and every shop has one with the same dates, this shop's is read and changed; an every-shop row is never changed from a one-shop account (the shop gets its own row). Quantity tiers and customer, country, currency or combination prices are never read or changed here. A price the shop refuses (HTTP 400) is listed in `failed` and the others go on.
  - `prestashop.Changes` lists the methods each write node needs per resource (`order_histories` POST; `products` PATCH; `specific_prices` POST and PATCH), and `Access.MissingChanges` what a key lacks. A write the key may not make fails with `AccessError{Write: true}`, which does not mark the account for reconnecting.

### Stripe: billing reads, read-only

**`stripe`** registers in [`billing`](billing), the provider-neutral contract for a `billing-account`. Access is a restricted key (`rk_live_…` or `rk_test_…`) the owner makes in their own Stripe Dashboard with Read on Charges, Customers, Disputes and Invoices and None on everything else; it is sent as a Bearer token to api.stripe.com only, with a pinned `Stripe-Version`, never a `Stripe-Account` header. `New` refuses a secret key (`sk_`, it can do everything) and a publishable key (`pk_`) before any request. Stripe gives a key no way to read its own permissions, so `Check` (for the host, before it saves the key) reads one page of each resource and sends `WriteProbes`: empty POSTs that would update objects that can't exist, one per write permission it tests. 403 means no write; 404 means the key may write and it is refused; any other answer refuses the key too (fails closed). Reads are GETs, 100 per page with `starting_after`, capped per node; amounts become decimal text per currency (zero- and three-decimal currencies included) and are never added across currencies. Only the fields in the package's types are decoded: no card or bank details, billing details, addresses, phone numbers, metadata, descriptions, receipt links or dispute evidence. Every answer carries `livemode`. Sources (read 2026-12-13): docs.stripe.com/keys/restricted-api-keys, /keys/permissions-reference, /rate-limits, /api/pagination, /api/errors, /search.

### Xero: accounting reads, read-only, one organisation

**`xero`** registers in [`accounting`](accounting), the provider-neutral contract for an `accounting-account`. The owner signs in with Xero (`oauth.Xero()`: authorization code with PKCE and the client secret); `oauth.XeroAccounting` asks for Xero's granular read-only scopes only (`accounting.invoices.read`, `accounting.contacts.read`, `accounting.payments.read`) and `offline_access`: no write scope, no broad `accounting.transactions`, no sign-in scopes. The provider offers nothing until a host turns its capabilities on (`WithPendingFor(KindAccounting, …)`). One account reads one organisation: its `TenantID` is sent as `xero-tenant-id` on every request, and `xero.ThisConsent` (with `Connections` and `AuthEventID`) gives the host the organisations a consent connected, so it can keep one and `RemoveConnection` the others; `Revoke` revokes a refresh token. The `Client` sends GETs only, to api.xero.com/api.xro/2.0 through `egress.Client`; `where` filters are written from fixed words, dates and UUIDs only, and contacts are found with `searchTerm` and matched exactly afterwards. Pages of 100, capped per node, `summaryOnly=true` on invoices. Only the fields in the package's types are decoded: no line items, account codes, tax lines, attachments, notes, URLs, addresses, phone numbers, bank or tax details. Amounts are decimal text with two places, never added across currencies; dates are the organisation's calendar dates. A 401 for a missing scope is `MissingScopeError`, any other 401 and a 403 mean reconnect, a 429 carries Xero's `Retry-After`. `xero/xerotest` is a fake Xero (identity with rotating refresh tokens and a 30-minute grace, connections, the three lists with the `where` subset) for tests and local development. Sources (read 2026-12-14): developer.xero.com/faq/granular-scopes, /faq/oauth2, /faq/limits, /pricing; github.com/XeroAPI/xero-prompt-library. Decision record: ADR-038 in UseCoded/coded.

### File stores: SFTP and S3-compatible storage

[`files`](files) is the provider-neutral contract for a `file-store`: a folder the owner picked when connecting (`Account.Root`) on an SFTP server or in a bucket. Every path is relative to it and checked by `files.CleanPath` (no `.`, `..`, empty parts, leading `/`, backslashes or control characters), so nothing a run carries reaches a file outside it. Reads and writes are capped at 1 MiB, a folder with more than 5,000 entries is refused, and there is no move, delete or permission change anywhere in the contract. `files.NewSince` is file-new's cursor (the newest modification time handed out, and the names at that time); `files.Save` makes a write safe to retry (a file already there with the same content is the answer, one with other content is never replaced).

**`sftp`** speaks SFTP only: after the handshake it asks for the `sftp` subsystem and never opens a shell, runs a command or forwards anything. The server's host key is never trusted blindly: `sftp.Check` (for the host, when the owner connects) stops after the key exchange and returns the key's SHA-256 fingerprint to show the owner unless they confirmed or typed one; a key that doesn't match is refused, and once pinned (`Account.HostKey`) any other key is `files.ErrHostKeyChanged`, which wraps `connect.ErrNeedsReconnect`. The server's address goes through `egress.Dialer`. The connected folder is resolved once by the server (realpath), and the folder of every path must resolve inside it, so a symbolic link can't lead out; links themselves are skipped by List and refused by Read and Write. A write goes to a temporary name in the same folder and is renamed into place: a plain SFTP rename never replaces a file (`Create`), and replacing needs the server's `posix-rename@openssh.com` (`Replace`). Password or private key (OpenSSH or PEM, with a passphrase if it has one); keyboard-interactive is not used.

**`s3`** signs each request with AWS Signature Version 4 (its own signer, tested against the examples in Amazon's documentation) and sends it through `egress.Client`. One connection is one bucket and one prefix; path-style or virtual-hosted addressing (path-style always for bucket names with dots). It lists one level (ListObjectsV2 with a delimiter), reads with GET, and writes with PUT, with `If-None-Match: *` for a new file, so an existing object is never replaced unless the write asks to. It never deletes, copies or changes a bucket. Error answers keep S3's code only, never its message.

Both register in `files` from their `init`; a host that needs other options (`AllowPrivateHosts` for a local test stack) registers its own `Opener`. Their tests run against throwaway containers: OpenSSH added to an Alpine image, and an S3 server, MinIO by default or rclone's (`SFTP_TEST_IMAGE`, `S3_TEST_IMAGE`, `S3_TEST_SERVER`; `*_TEST_REQUIRE=1` fails instead of skipping when Docker or the image is missing). Locally they default to a registry mirror; CI pulls public images pinned by digest (plain Alpine, and rclone, since MinIO no longer publishes public images). Every operation on an SFTP server has a time limit (idle reads and writes, the handshake, each operation), and a test with stalling servers checks each one.

### Egress: addresses an owner typed

[`egress`](egress) is the HTTP client for an address an account owner typed (a WooCommerce shop): HTTPS only; the address actually dialled, after DNS, must be public (no loopback, private, link-local, CGNAT or documentation ranges); no redirects (a `RedirectError` says where it pointed, without its query); no proxy from the environment; a time limit and `ReadBody` with a size limit. `egress.StoreURL` checks a typed address before it is saved (`magento.ParseStoreURL` first cuts a pasted `/rest/V1`). `imapsmtp` uses the same `egress.Public` ranges. For a TCP service (an SFTP server), `egress.ServerHost` checks a typed host before anything is dialled and `egress.Dialer` checks the address it connects to.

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

## Linking a Telegram chat

A chat isn't signed in to: the owner presses **Start** on a bot. [`telegram`](telegram) is a small Bot API client for the host's side of that, and for sending.

```go
c := &telegram.Client{Token: botToken}             // from the host's secret store; never logged, never in an error
link := telegram.StartLink("my_bot", code)         // https://t.me/my_bot?start=<code>, code: 1-64 of A-Z a-z 0-9 _ -
// The owner opens the link and presses Start; the host gets "/start <code>"
// through a webhook (SetWebhook + CheckSecret) or GetUpdates, and stores the
// chat id as a chat-account profile.
code, ok := telegram.StartPayload(update.Message.Text)
sent, err := c.Send(ctx, chatID, telegram.Text{Title: "Sort my email", Body: "New email in My boss", LinkURL: "https://example.com"})
```

- **Plain text in, escaped HTML out.** `Send` escapes `<`, `>`, `&` and `"`, puts the title in bold, turns link previews off and adds the link as one button. Text longer than 4096 characters (counted in UTF-16 code units, the unit Telegram counts in) becomes up to 4 messages, cut at a blank line, line break or space; the rest is cut with "…".
- **Errors say what to do.** `(*telegram.Error).ChatGone()` (403, the owner blocked the bot, or 400 "chat not found"): the link must be made again, and the error unwraps to `connect.ErrNeedsReconnect`. `RateLimited()` (429) carries `RetryAfter`; `MaxRetryWait` waits short ones out. `Temporary()`: no answer, 429 or 5xx.
- **The token never leaks.** It is in every request URL, so transport errors are reduced to "request failed": no error text holds the URL. A test checks it.
- **What leaves the host:** the message text, to Telegram's servers. Telegram does not say where it keeps bot chats.
- Limits used here, from the [Bot API](https://core.telegram.org/bots/api) (10.5, 2026-11-22) and the [bots FAQ](https://core.telegram.org/bots/faq), read 2026-12-11: 4096 characters per message; about 1 message a second per chat, 20 a minute in a group, 30 a second overall; a deep-link parameter of up to 64 characters; a webhook secret token of 1-256 characters, sent back in `X-Telegram-Bot-Api-Secret-Token`; `getUpdates` doesn't work while a webhook is set.

## Google Sheets: only the spreadsheets the owner picked

[`sheets`](sheets) reads and adds rows on a **`spreadsheet-account`**: a Google sign-in of its own whose token carries `drive.file` and nothing else of Drive, Sheets, Gmail or Calendar (`openid`, `email`, `drive.file`). With `drive.file`, Google lets the app open only the files the person picked for it in the [Google Picker](https://developers.google.com/workspace/drive/picker/guides/overview) or that the app created. It never asks for `spreadsheets`, `drive` or `drive.readonly`, which reach every file the person has.

- **Picked, twice over.** The host records the ids the Picker returns in the profile's `files` (`connect.Account.Files`). The spreadsheet and the tab are node **settings**, set when the owner picks; the input packets have no field for them (unknown fields are refused). Any spreadsheet not in `files` is refused before a request, and Google answers 404 for one the app may not open.
- **A connection of its own.** Its token can be handed to the Picker in the browser because it reaches nothing but picked files. A grant added to the owner's mail account would put a Gmail-scoped token there instead.
- **Read as shown.** `values:batchGet` with `FORMATTED_VALUE`: formulas never leave the sheet, only what they show. One request per read; up to 1,000 rows and 100 columns; each cell cut to `maxCellChars` (`cellsCut` counts them); `more` and `nextRow` page on. Cell texts are written by whoever can edit the spreadsheet: a host screens them before a model reads them.
- **Add as text.** `values.append` with `valueInputOption=RAW` and `INSERT_ROWS`: a value that starts with `=` stays text and never becomes a formula, so a value from outside can't make the sheet fetch a link (`IMPORTXML`, `HYPERLINK`) or read other cells. Numbers and true/false keep their type; null leaves a cell empty. Up to 100 values of 5,000 characters. Rows are never changed or deleted.
- **Never twice, with a key column.** With `keyColumn` set (a column after the last value), the row's `idempotencyKey` is written there, and the column is read first: a key already there adds nothing (`alreadyAdded`). Without it, a retry after an unclear failure can add the row twice.
- **Errors.** 401 or a missing scope: `connect.ErrNeedsReconnect`. 404 or an unknown tab: `NotFound()` (deleted, renamed, or no longer shared: pick it again). 403 on the file: `Forbidden()` (view only). 429: waited out up to `maxWait`, then `RateLimited()` for the runtime to retry.
- **Limits used here**, from Google's [Sheets API limits](https://developers.google.com/workspace/sheets/api/limits) and [scopes](https://developers.google.com/workspace/sheets/api/scopes), read 2026-12-13: 300 read and 300 write requests a minute per project, 60 of each per user; a 2 MB request is recommended at most; `drive.file` is non-sensitive, `spreadsheets` sensitive, `drive` and `drive.readonly` restricted. Google states no per-cell limit for the API; the limits above are this package's.
- **Pending.** Google's `spreadsheet-account` capabilities are in `ProviderInfo.Pending` and `drive.file` is in `GoogleWorkspace.NotOffered` (`scopes.json` `notOffered`): a host asks for it only after adding it to its consent screen, setting up the Picker (an API key and the Cloud project number as app id) and turning the capability on.
- **REST, MCP later.** Google's Sheets MCP server's `get_values` and `append_values` tools accept `drive.file`, so the client can gain an MCP transport behind the same methods.

## Linking Slack

The owner installs the host's Slack app (OAuth v2, bot scopes only). [`slack`](slack) is the client for that, and for sending.

```go
app := slack.App{ClientID: id, ClientSecret: secret, RedirectURL: "https://example.com/slack"} // secret from the host's store
url := app.InstallURL(state, []string{slack.ScopeChatWrite})       // a direct message from the app
url  = app.InstallURL(state, []string{slack.ScopeIncomingWebhook}) // Slack's install screen picks a channel
in, err := (&slack.Client{}).Exchange(ctx, app, code)               // bot token, workspace, the person's member id, the webhook
c := &slack.Client{Token: in.BotToken}
sent, err := c.PostMessage(ctx, in.UserID, slack.Text{Title: "Sort my email", Body: "New email in My boss", LinkURL: "https://example.com"})
sent, err  = c.PostWebhook(ctx, in.Webhook.URL, slack.Text{Body: "New email in My boss"})
```

- **Two scopes, one at a time.** `chat:write` lets the app post to the person's direct message with it, by their member id. `incoming-webhook` adds Slack's channel picker to the install screen and returns a webhook for that channel; the app needs no `chat:write` and no channel-reading scope for it.
- **Plain text, never markup.** The title is a header, the body plain-text sections of up to 3000 characters (up to 4; the rest is cut with "…"), the link one button. Mentions such as `<!channel>` show as typed and notify nobody. The top-level fallback text is escaped (`&`, `<`, `>`).
- **One token per workspace.** Slack returns the same bot token to everyone who installs the app in a workspace. `Revoke` (`auth.revoke`) turns off the bot user and its webhooks for all of them: a host revokes it when the last person there unlinks, or when Slack sends `app_uninstalled` / `tokens_revoked` (`Verify` checks the request's signature, `ParseEvent` reads it).
- **Errors say what to do.** `ChatGone()` (the app removed, a revoked token, an archived channel, a turned-off webhook) unwraps to `connect.ErrNeedsReconnect`. `RateLimited()` carries `RetryAfter`; `MaxRetryWait` waits short ones out. `Temporary()`: no answer, 429 or 5xx.
- **Secrets never leak.** Tokens go in the Authorization header; a webhook URL is never in an error. `ValidWebhookURL` accepts `https://hooks.slack.com/services/…` only, so a stored value can't point a request elsewhere.
- **What leaves the host:** the message text, to Slack's servers; it stays in the workspace under its retention settings.
- Limits used here, from [docs.slack.dev](https://docs.slack.dev) read 2026-12-13: about one message a second per channel (chat.postMessage); a text of at most 4000 characters recommended; Block Kit sections of 3000 characters, headers of 150, button labels of 75 and URLs of 3000; signed requests older than five minutes are refused.

## Posting to Microsoft Teams

Teams is a chat on a Microsoft 365 account, through Graph with the person's delegated token. A message is posted **as the person**, never as a bot; work and school accounts only.

```go
c, _ := msgraph.New(account)                     // the Microsoft 365 account, with the Teams scopes granted
teams, _ := c.JoinedTeams(ctx)                   // Team.ReadBasic.All
chans, _ := c.Channels(ctx, teams[0].ID)         // Channel.ReadBasic.All
chats, _ := c.GroupChats(ctx)                    // Chat.ReadBasic; one-on-one and meeting chats are left out
p, err := c.PostChannelMessage(ctx, team, channel, msgraph.ChatText{Title: "Sort my email", Body: "New email in My boss"}) // ChannelMessage.Send
p, err  = c.PostChatMessage(ctx, chat, msgraph.ChatText{Body: "New email in My boss"})                                       // ChatMessage.Send
```

- **Ask for one side only.** `oauth.TeamsChannelScopes` (list teams and channels, post in a channel) or `oauth.TeamsChatScopes` (list chats, post in a chat), on top of the account's own scopes; none needs an administrator's consent. `teams-send` lists both send scopes in its `x-scopes`.
- **Offered once the host turns it on.** Microsoft 365's `chat-account` is in `Pending`: people in other organisations can consent to these scopes only for an app from a verified publisher, so a host offers Teams with `WithPending` once its app registration is verified.
- **Plain text in, escaped HTML out.** `TeamsHTML` puts the title in bold, keeps line breaks and adds the link last; a body over 12000 characters is cut.
- **Errors say what to do.** `TargetGone(err)` (404, or 403 after the person left): link the destination again, the account still works. A 401 unwraps to `connect.ErrNeedsReconnect`. A 429 the client didn't wait out carries `RetryAfter`.
- Graph can't create a chat and doesn't post to the person's own chat with themselves; a message in a channel or a group chat is seen by its members.

## Credentials stay with the host

Nodes never store tokens or passwords. The host (for example the app that runs your flows) keeps each account profile, encrypted as it sees fit. It gives the node a resolved account at run time through [`connect.Credentials`](connect/connect.go), and refreshes OAuth tokens before handing them over. When a provider rejects an account, the node reports it through `Credentials.Invalid` and the host asks the owner to reconnect.

## Safety rules every provider follows

- **Sends and store writes need approval.** `mail-send`, `mail-forward`, `calendar-create-event` (its attendees get invitations), `calendar-respond` and the shop writes (`shop-order-cancel`, `shop-order-hold`, `shop-product-texts-update`, `shop-image-alt-update`, `shop-prices-update`) refuse any packet without an `approval`; the input schemas require it. CI checks this for every node tagged `approval`.
- **Writes are idempotent.** Every write carries an `idempotencyKey`. A retry with the same key never labels, drafts, sends or adds an event twice. A Sheets row is never added twice when the node has a key column; without one, it can be (the node says so).
- **The cursor moves after the work.** `mail-new` returns its next cursor, and the host commits it only once the run has handled the messages, so a crash never loses or repeats an email.
- **A reply goes back, not wider.** A `mail-draft` reply (`inReplyTo` set) may leave out `to` and `subject`. Every provider then applies the same rule (`mail.ReplyRecipients`): the original's Reply-To when it has one, else its sender, never its other recipients. The subject becomes "Re: " and the original's. A new message still needs both.
- **Least access.** Free / busy returns availability only. Finding a flow's events reads only events stamped with one of its group keys, never their descriptions or guests' addresses. Listing events reads the owner's own calendars only (never one shared with them), returns a private event as its times, never returns a video-call join link, and leaves descriptions out unless the node's `includeDescription` is on. Event titles, places, guests and descriptions are text other people wrote: a host screens them before a model sees them. Hosts request the narrowest scopes the flow needs. A `chat-account` has no OAuth scopes of its own: its node only messages the one chat the owner linked. Teams, which posts with the owner's Microsoft 365 token, asks only for the send scope of the side it posts to. A `spreadsheet-account` has `drive.file` only, and its nodes reach only the spreadsheets the owner picked. Teams, which posts with the owner's Microsoft 365 token, asks only for the send scope of the side it posts to.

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
profiles/*.schema.json account profile kinds (mail, calendar, shop, chat, spreadsheet, crm, billing, accounting)
packet/                Go types for the packets (a test keeps them in sync)
connect/               host contract: Credentials, Cursors, errors
mail/, calendar/, shop/ provider-neutral interfaces; providers register here
billing/               provider-neutral billing reads (read-only); providers register here
accounting/            provider-neutral accounting reads (read-only); providers register here
shopops/               the owner's reports and store writes: provider-neutral rules over shop providers
egress/                HTTP client for owner-typed addresses (public HTTPS only)
nodes/*.go             the node handlers (package nodes, next to the manifests)
msgraph/               Microsoft 365 provider (Graph): mail, calendar, Teams
gmail/                 Gmail provider (Gmail API)
gcal/                  Google Calendar provider (Calendar API; free/busy only)
imapsmtp/              any mailbox over IMAP + SMTP
woocommerce/, shopify/ shop providers (orders, read-only)
magento/               Magento Open Source / Adobe Commerce shop provider (orders; stock and customers for owner flows), read-only
prestashop/            shop provider (orders, the owner's reports and approved store writes; Webservice)
telegram/              Telegram Bot API client: send, link updates, webhook
stripe/                Stripe billing provider: restricted key, read-only, write probes (Check)
xero/                  Xero accounting provider: OAuth, one organisation, read-only; identity calls for the host; xerotest fake
crm/                   CRM nodes' provider-neutral interface and rules (reads, compare-before-save, notes once)
hubspot/               HubSpot CRM provider (contacts, companies, open deals; contact saves and notes after the owner's OK)
slack/                 Slack client: install (OAuth v2), send, webhooks, revoke, event signatures
sheets/                Google Sheets: read rows, add a row, on picked spreadsheets only (drive.file)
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
