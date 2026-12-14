# Working with the IDNTEQ console

The OTA platform works on its own: its web app has a dashboard, the management
pages, users and roles, and its own sign-in. When an IDNTEQ console is present,
the console composes the engine into its own dashboards: one origin, one sign-in,
one navigation. This document is what the engine serves for that (integration
contract, version 2). Without a console none of it is needed.

| Part | Where | Sign-in |
|---|---|---|
| Manifest | `GET /.well-known/idnteq.json` | none |
| Metrics | `GET /metrics` (Prometheus text) | none |
| Widgets | `GET /ui/widgets.js` (ES module) | none for the script; the data needs read access |
| Pages | the web app, under any path prefix | as usual |
| Identity | the `X-Idnteq-Identity` header on any request | replaces sign-in |

## Settings

| Variable | Meaning |
|---|---|
| `OTA_INSTANCE` | the instance id: in the manifest, as the `instance` label of every metric and as the audience of identity tokens. Default `OTEL_SERVICE_INSTANCE_ID`, else `ota-platform` |
| `OTA_IDENTITY_SECRET` | the key the console signs identity tokens with, at least 32 bytes. Unset: the header is ignored |
| `OTA_PRODUCT_NAME` | the name in the manifest and the web app |

## Manifest

```json
{
  "contract": 2,
  "product": "ota-platform",
  "name": "OTA Platform",
  "version": "dev",
  "commit": "232483c",
  "instance": "otaplat",
  "stages": ["ota_engine"],
  "capabilities": ["metrics", "widgets", "embed", "identity"],
  "pages": [
    {"function": "dashboard", "label": "Dashboard", "path": "/"},
    {"function": "campaigns", "label": "Campaigns", "path": "/campaigns/"},
    {"function": "keys", "label": "Key imports", "path": "/key-imports/", "role": "admin", "roles": ["key_custodian"]}
  ],
  "widgets": [
    {"tag": "idnteq-ota-campaign-overview", "name": "Campaign", "size": "medium", "attributes": ["base", "instance", "campaign", "simulation"]},
    {"tag": "idnteq-ota-campaign-globe", "name": "Campaign globe", "size": "wide", "attributes": ["base", "instance", "campaign", "simulation"]}
  ]
}
```

`pages` lists every page of the web app's navigation (shortened above). `roles` names the
product roles that may also open a page (Key imports: `key_custodian`). An engine without
the web app (`OTA_WEB_DIR` unset) lists no pages and no widgets, and its only capabilities
are `metrics` and, with `OTA_IDENTITY_SECRET` set, `identity`. `version` and `commit` come from the build.
The capability `campaign_globe` is listed while the campaign globe is on (engine settings, off by
default). The globe page and widget stay listed either way: while the globe is off they say
so, with a link to the settings for an admin.

## Metrics

`/metrics` has every engine metric: the stage series `pipeline_stage_*` with
`stage="ota_engine"` (see `deployments/README.md`, Stage metrics) and the engine's own
`ota_*` series. Every series carries `instance="<OTA_INSTANCE>"`, the same id as the
manifest, however it is scraped. With `OTEL_EXPORTER_OTLP_ENDPOINT` set, the same metrics
also go out over OTLP with `service.instance.id` set to that id.

## Widgets

Framework-free custom elements in an open shadow root, styled only with the shared lab
tokens (`--c-*`, `--f-*`, `--fs-*`, `--s-*`, `--r-*`; `web/styles/lab-tokens.css`), so they
take the host's theme. The web app's own pages use the same elements.

```html
<script type="module" src="/p/otaplat/ui/widgets.js"></script>
<idnteq-ota-campaign-overview base="/p/otaplat/" instance="otaplat"></idnteq-ota-campaign-overview>
<idnteq-ota-campaign-globe base="/p/otaplat/" instance="otaplat" no-summary></idnteq-ota-campaign-globe>
```

| Attribute | Both elements |
|---|---|
| `base` | the engine's base URL: `/` standalone, `/p/<instance>/` behind the console. Default: the folder above `widgets.js`. Every request is built from it |
| `instance` | the instance id, passed on in events |
| `campaign`, `simulation` | what to show. Without either: the newest running campaign, else the newest one that has started, moving on to a newer one when it starts |

`<idnteq-ota-campaign-overview>` shows the campaign's name and status, a progress ring with
one arc per outcome, the outcomes with their counts, the rate, the time left and the local
issues found. `campaign-link` sets the link of the name (`{id}` replaced; default
`<base>campaigns/view/?id={id}`). Choosing the name dispatches `idnteq-select` (bubbles,
composed, cancelable) with `{kind: "campaign", id, instance, label}`; a host that calls
`preventDefault()` keeps the link from opening and shows the campaign itself.

`<idnteq-ota-campaign-globe>` is described in `campaign-globe.md`. `no-summary` leaves out
its ring and outcomes, for a host that shows the overview beside it.

While the campaign globe is off, the globe element shows "The campaign globe is off." (with a
link to the engine's settings for an admin, `settings-link` or `<base>settings/`), and the
overview shows a campaign's card counts from the campaign itself, without local issues.

Both read the campaign globe API (`/api/v1/campaigns/:id/globe`, `/issues`) with the
browser's cookies: behind the console that is the console's sign-in, forwarded as the
identity header. An app that calls the engine directly sets the `authorization` property
(`"Bearer <API key>"`).

## Pages

The console's proxy serves the engine under `/p/<instance>/` and sends
`X-Forwarded-Prefix: /p/<instance>`. The engine puts that prefix in front of every link,
script and API call of the web app (`docs/api-v1.md`, Serving the console), so one build works
under any prefix.

With `X-Idnteq-Embed: 1` (the proxy sends it) or `?embed=1`, every page leaves out its
sidebar and top bar; the console supplies navigation and sign-in. Opened directly, the same
page has the web app's own shell.

## Identity

Behind the console nobody signs in a second time. The proxy sends:

```
X-Idnteq-Identity: <JWT, HS256>
```

The engine trusts it only when `OTA_IDENTITY_SECRET` is set, and checks the signature,
`iss` (`idnteq-console`), `aud` (its `OTA_INSTANCE`) and `exp` (30 seconds of clock skew
allowed). The request is then made as the console user `sub` with the role `role`:

| Console role | Engine role | Can |
|---|---|---|
| `viewer` | `viewer` | read |
| `operator` | `operator` | read, run campaigns, manage cards without keys, card groups, scripts and CAP files |
| `admin` | `admin` | everything, also profiles, card keys, key imports, users and the audit trail |

The console can also give a user an engine role as `product_role` (contract version 2), for
the engine's `key_custodian` (card keys and key imports). The engine then applies that
role instead of `role`: a console viewer with the product role `key_custodian` reads
everything and works on card keys and key imports, as an engine key custodian does. The
product role may be any engine role (`viewer`, `operator`, `key_custodian`, `admin`); a token
with another product role is ignored. The audit trail names console users `console:<name>`. A token for another instance,
an expired token or a bad signature is ignored and the request needs a sign-in or an API key
as usual. State-changing requests need `X-Requested-With`, as with a session.
