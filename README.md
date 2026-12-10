# PushWard for Grafana

[![CI](https://github.com/mac-lucky/pushward-grafana-plugin/actions/workflows/ci.yml/badge.svg)](https://github.com/mac-lucky/pushward-grafana-plugin/actions/workflows/ci.yml)
[![Website](https://img.shields.io/badge/pushward.app-5B4FE5?logo=safari&logoColor=white)](https://pushward.app)
[![App Store](https://img.shields.io/badge/App_Store-Download-0D96F6?logo=apple&logoColor=white)](https://apps.apple.com/app/id6759689999)

A Grafana App plugin that turns Grafana alerts into PushWard Live Activities on your phone: a live timeline sparkline on the Lock Screen and Dynamic Island that updates while an alert is firing and closes out when it resolves. It can also poll PromQL on a schedule and publish the results as PushWard Home and Lock Screen widgets, so it replaces the standalone `pushward-grafana` container.

What it is: the in-Grafana setup and management layer for PushWard. One click wires up a webhook contact point, validates your key, and (with the backend) builds the timeline inside Grafana, so there is no separate container to run and no separate Prometheus scrape config for the bridge to read alert history. It reuses your existing Grafana datasource.

What it isn't: a native contact-point type. Grafana hardcodes those in core, so no third party can add one; every integration, including Grafana's own OnCall, delivers over a webhook contact point. This plugin makes that setup first-class, it does not replace the webhook.

## Features

- Connect wizard: one click creates the PushWard webhook contact point (no manual URL or header copying) and a scoped service-account token.
- Embedded timeline bridge: the Go backend queries your Grafana datasource for the alert's metric history and pushes a live timeline Live Activity. No `pushward-grafana` container required. It reads the rule's query with the Connect wizard's service account, so this works without the `externalServiceAccounts` toggle. On a paid PushWard plan the timeline gets a new point every poll interval while the alert fires; a rule on a different datasource repeats its last alert value instead. The free plan's 250 Live Activity updates a month would not last a day of that, so there the timeline updates only when Grafana sends the alert.
- Widget engine: declare `value`, `progress`, `status`, `gauge`, `stat_list`, `trend` or `countdown` widgets in the config; the backend polls each on its own interval (`on_change` or `always` mode, multi-series fan-out) and publishes them to your PushWard widgets.
- Management: see current Live Activities and a recent delivery log, send a test notification, or fire a test timeline.
- Alert-rule links: "View in PushWard" on alert rules and instances.

## Requirements

- Grafana 12.3 or newer (unified alerting plus app-plugin IAM service accounts).
- A PushWard account and an `hlk_` integration key from the [PushWard app](https://apps.apple.com/app/id6759689999). The `notifications` capability is needed for test notifications; the `widgets` capability is needed to publish widgets. Docs: <https://pushward.app/docs/integrations/grafana>.
- A Prometheus or VictoriaMetrics datasource in Grafana, for the timeline history and widget queries.

## Install

The plugin is not in the Grafana catalog yet, so it ships unsigned. However you install it, you have to allowlist its id (`pushward-alerts-app`) or Grafana will refuse to load it. Unsigned plugins do not load on Grafana Cloud, so this is self-hosted only for now.

### Bare metal or a bind-mounted plugins directory

Download the ZIP from the [latest release](https://github.com/mac-lucky/pushward-grafana-plugin/releases/latest), unzip it into your Grafana plugins directory (default `/var/lib/grafana/plugins`), and allowlist it:

```ini
# grafana.ini
[plugins]
allow_loading_unsigned_plugins = pushward-alerts-app
```

Restart Grafana.

### Docker or Kubernetes

Set env vars instead of editing `grafana.ini`. An in-container `grafana.ini` edit is lost the next time the container is recreated (image pull, `docker compose up`, a redeploy); the env var is not. This bites people, so prefer it for anything containerized:

```bash
GF_PLUGINS_ALLOW_LOADING_UNSIGNED_PLUGINS=pushward-alerts-app

# Optional: let Grafana download and install the plugin on startup (Grafana 11.5+),
# instead of dropping the unzipped files into the plugins volume yourself.
GF_PLUGINS_PREINSTALL=pushward-alerts-app@0.5.0@https://github.com/mac-lucky/pushward-grafana-plugin/releases/download/v0.5.0/pushward-alerts-app-0.5.0.zip
```

Bump the version in both the tag and the file name to match the release you want. Without `PREINSTALL`, mount the unzipped plugin into the plugins volume and keep only the allowlist var.

Then enable the app under Administration > Plugins and data > Plugins > PushWard and open its Configuration page.

## Configure

1. Open Administration > Plugins and data > Plugins > PushWard > Configuration.
2. Paste your `hlk_` key and pick the datasource to read history from.
3. Run Connect. It creates the webhook contact point and a scoped viewer service-account token, and routes your alerts to it.
4. Optional: tune severity mapping, history window, and poll interval, and declare widgets. Fire a test timeline to confirm the whole path before you depend on it.

**Send test notification** on the Connect page pushes a sample alert named `PushWard test`, the way your alert pushes go out with the current settings, and right after it adds that alert's resolved notification to the app's list without a push. Without it the app would count every test as an alert firing for good, since nothing ever resolves one. So a press costs two notifications on your plan, or one with an encryption key, where the test is a single encrypted push. If PushWard refuses the second one, for example because the press used up your plan, the Connect page says so and the app counts the test as firing until a later press goes through or you delete it. An encrypted test carries no alert details, like every encrypted push, so the app counts it as firing whenever it groups your Grafana notifications by alert (see below).

Any signed-in member of the organization sees the plugin status on the Overview and Connect pages. The Activities and Widgets pages need the Editor role in the organization; sending a test and ending a Live Activity need Admin. The check reads only the role in the organization, because that is all Grafana passes to the plugin: a Grafana server admin who is a Viewer or Editor there gets the same answer as any other Viewer or Editor. A Viewer sees a message saying so instead of the data, and anonymous access gets nothing. Only the `pushward-alerts-webhook` service account that Connect creates can post alerts to the webhook, and only once the plugin holds that account's token in `secureJsonData.webhookToken`. Connect sets up both. A contact point you set up by hand has to use that account's token, or its service account's login has to be listed in `jsonData.webhookLogins` (see [Provision (GitOps)](#provision-gitops)).

Every alert's Live Activity gets the same **Priority** (0-10, default 5). Turn on **Priority from severity** (`priorityFromSeverity: true` in `jsonData`) to take it from the severity label instead: critical alerts get 10, info and `none` alerts 1 (or **Priority**, if lower), everything else keeps **Priority**. When a more severe instance of a firing alert shows up, the activity is raised to match. Two things follow from the priority, and both count every app and integration on your PushWard account, not just Grafana. When the account runs out of Live Activity slots, the lowest-priority activities are pushed off first (and come back when a slot frees). And iOS uses it to rank activities in the Dynamic Island and Smart Stack. That is why it is off by default.

**Live Activities** decides which alerts get a timeline Live Activity. With **All alerts** (the default, `activityMode: "all"`) every alert routed to the contact point gets one. With **Only labeled alerts** (`activityMode: "labeled"`) only alert rules carrying the label `pushward_activity="true"` do. The label works the other way too: `pushward_activity="false"` keeps a rule out of Live Activities even in **All alerts**. Any other value, or no label, follows the setting. An alert left without a Live Activity is not dropped: it gets one push notification when it starts firing and one when it resolves, whether or not **Also send a push notification** is on, with the **Notification priority** and **Repeat until acknowledged** settings below. Those pushes do not link to an activity and the alert does not show on the Activities page. The first instance of an alert decides for the whole alert name, so a rule should carry the label on every instance, not on some of them. Changing the setting does not touch Live Activities that are already running.

Turn on **Also send a push notification** if you want a normal banner / Lock Screen push alongside the timeline Live Activity, one when an alert starts firing and one when it resolves. The Live Activity is quiet by design, so this is the switch to flip when you want an alert to actively interrupt. Pick a **Notification priority** for those pushes: Silent (quiet, Lock Screen only), Normal (a regular alert), or Critical (breaks through Focus and silent mode, if your PushWard account has the critical-alert entitlement, otherwise it falls back to time-sensitive). The priority applies to both the firing and resolved push. It is off by default and applies to every alert routed to the PushWard contact point.

With that push on, **Repeat until acknowledged** makes the firing push come back every **Repeat every** seconds (default 300, 30 to 3600) until someone taps Acknowledge on one of your devices, or until **Stop repeating after** runs out (default 3600, up to 10800). The resolve stops the repeats before the resolved push goes out, and so does ending the activity from the Activities page. Silent pushes never alert, so they cannot repeat and the switch is greyed out there. PushWard keeps at most 25 repeating notifications per account, counting every app and integration that sends them; past that, or whenever the server refuses the acknowledge, the plugin sends the alert once without repeating and the delivery log shows `ack refused` with the reason. Turning the switch off does not stop repeats already running; those stop on Acknowledge or when they expire.

Every alert push, this one or that of an alert without a Live Activity, carries the alert's details as metadata, the set the PushWard relay sends for a Grafana alert: the labels `alertname`, `severity`, `instance`, `job`, `job_name`, `namespace`, `cluster`, `pod`, `container` and `service` (other labels stay out), the fingerprint, each annotation, the start time, the silence and rule links, and the values. The PushWard app uses them to group your Grafana notifications per alert, mark each one Firing or Resolved, and show how many alerts still fire; the detail gets a Silence button when Grafana sends a silence link. When an alert fires on several instances, the plugin pushes once for the first and once when the last one resolves, and the resolved push names the same instance as the firing push, so the app pairs the two.

Grafana notifications without these details are listed apart from the alerts, and the app counts them as firing alerts until you delete them. That goes for every Grafana notification you got before this version (all but the resolved ones of alerts with a `summary` annotation) as soon as the first notification with details arrives. Delete the old Grafana notifications in the app and the count is right again. Pushes sent while **Retract on resolve** was on or an encryption key was set (both below) carry no alert name either, and count the same way once you turn that off, or while the PushWard relay also sends you Grafana alerts.

The plugin remembers which instance a firing push named only while it runs. After a restart (saving the settings counts) it cannot tell, so each instance that was already firing before the restart adds a resolved notification to the app's list when it resolves, without a push, even while other instances of the alert still fire. It tells those instances by the start time Grafana sends. After a Grafana restart the plugin starts when Grafana first calls it, often with the next alert, so an instance that started firing in between counts as one from before the restart and can cost a notification too. The resolved push still goes out once per alert: when the last instance resolves, or for an alert the plugin is no longer tracking, with the first one to resolve, unless another instance fires in the same webhook. An alert gets at most 32 of these notifications after a restart, the resolved push included, and each one counts toward your plan's notifications. They go out after everything else in the webhook and are not retried, so one the plugin has no time left for (it gives a webhook 30 seconds) is not sent; the delivery log says how many. Ending a Live Activity from the Activities page sends no resolved push when the alert later resolves, only that silent notification.

An alert can still stay marked Firing in the app, until you delete its notification, when its end never reaches PushWard: Grafana never sends the resolve and the plugin's alertmanager check cannot step in (it needs Grafana's `externalServiceAccounts` feature toggle); more than 32 instances of one alert were firing across a restart; Grafana does not keep alert state across its own restarts, so every start time resets and the plugin cannot tell which instances fired before; or PushWard refused the resolved notification, for example once your plan's notifications are used up. A setting changed while an alert fires does the same, as no resolve names that alert afterwards: turning **Also send a push notification** off (for an alert with a Live Activity), switching **Live Activities** to **All alerts** while that push is off (for an alert without the `pushward_activity` label), turning **Retract on resolve** on, or setting an encryption key.

**Retract on resolve** (off by default) changes what a resolve does to the push. When the last instance of an alert resolves, the plugin asks PushWard to remove the alert's notification from your devices and sends no resolved push. The app keeps a removed notification in its history, though, and nothing after it says the alert resolved, so with this setting on the pushes leave `alertname` out of their metadata: otherwise the app would show those alerts firing for good. It lists them by thread, as it did before pushes carried metadata, and the test notification leaves the name out too. It is best effort: PushWard 1.20 or later on iPhone, iPad and Mac removes it, Apple Watch never does, and an app that was force-quit misses it. The resolved push still goes out as before when PushWard reports that no device could be reached, when the retract fails or hits the rate limit (it is not retried), when the Live Activity could not be ended and still shows the alert firing, and when another instance of the alert starts firing in the same webhook. The alert's notification is also taken back when the alert ends without a resolve: the stale sweep, ending the activity from the Activities page, or a resolve that arrives after a settings save restarted the plugin. Those have no resolved push to fall back on, so their retracts wait in a queue and go out one at a time, waiting out the rate limit when PushWard answers with one. A queued retract is dropped once the alert fires again, so one still waiting never takes the new notification down, and a resolve that sees the alert fire again in another webhook before it starts its retract sends neither the retract nor the resolved push: the new notification replaces the old one. One that sees it only once its retract has started sends no resolved push after a retract that fails or reaches no device. One that fails, or is still not through 2 minutes after it was queued, is given up and its notification stays up, and so is one that finds 32 already waiting, or one still queued when the plugin restarts; the delivery log shows each. A resolve that arrives after the plugin already ended the alert changes nothing on your devices: the alertmanager check usually gets there before Grafana's resolved webhook, and a resolved push it kept because the Live Activity could not be ended stays. When a queued retract of that end failed or found the queue full, the late resolve queues it again. A retract reaches every notification your PushWard account shows under that alert's collapse id, whichever key or integration sent it, and PushWard allows 10 retracts a minute per account across all of them. Two limits come from the collapse id following the alert name. Alerts without an `alertname` label share one id, so resolving one of them takes back the others, and their own resolves then send nothing until one of them fires again or a queued retract of that end fails; one that arrives while that retract still waits sends nothing, even if the retract then fails. A resolved push one of them sends can also go out ahead of a queued retract and be taken back with the rest. A resolve that arrives after a settings save cannot tell whether other instances of the alert still fire, so it takes their notification back too. And the retract reaches the devices a little later than a normal push, so an alert that fires again seconds after its retract went out can lose its notification to it.

### End-to-end encryption

Paste the key from Settings > End-to-End Encryption in the PushWard app into **End-to-end encryption key** and save. From then on the plugin encrypts the title, subtitle and body of every push notification it sends, and only devices that hold the key can read them. The Configuration page shows the Key ID of the saved key; it should match the Key ID the app shows next to the key. The test notification on the Connect page is encrypted as well and reports the Key ID it used.

What stays readable to PushWard is what it needs to deliver the push: the priority, the thread id (`grafana`), the collapse id, the activity slug the push links to, and the tag on a repeating push. The last three are hashes, not the alert name. An encrypted push leaves out the metadata an unencrypted one carries, since it repeats the alert's name and labels, so the app cannot group it by alert and lists your Grafana notifications by thread, as before. With a key the plugin adds no resolved notifications without a push either, and the test notification is a single encrypted push. The timeline Live Activity is not encrypted, though, and it carries the alert name and summary, so the key keeps the alert text out of your notification history but not out of PushWard entirely. A device without the key, or on a PushWard app older than 1.17, shows a placeholder instead of the text.

With an integration key that belongs to an organization, the encryption key has to be the organization's, not the one under your own Settings. An admin creates it (`pushward e2e generate`, or `openssl rand -hex 32`; **Create Key** in the app would make it their own key) and hands it out, and members add it in PushWard 1.18 or later under Settings > End-to-End Encryption > Organization Keys, by QR code or paste. A member without the key sees a locked notification on 1.17 or later; older apps show the placeholder. Setup: https://pushward.app/docs/notifications/encryption#organizations

PushWard can switch encryption for organizations off on its side. While it is off, an encrypted send from an organization key is refused, so alert pushes arrive without their text, saying PushWard has not enabled encryption for organizations yet, and the test notification on the Connect page reports that instead of sending. Remove the encryption key or use a personal integration key until it is back on.

A saved key that does not parse is never a reason to send the alert in the clear. The push still goes out, saying only "Grafana alert firing" (or "resolved") and "Encryption key invalid, check the PushWard plugin settings", and the Overview and Configuration pages show what is wrong with the key. To go back to unencrypted pushes, press Reset next to the key and save.

## Widgets

Each entry in the `widgets` array is one query published as a PushWard Home or Lock Screen widget. A slug, a query and a template is the whole minimum; everything below is optional.

The value is sent with two decimal places, and at least three significant digits so 0.0042 stays 0.0042 rather than 0. `update_mode: on_change` compares those rounded values, so noise past the second decimal no longer pushes the widget on every poll. A `stat_list` row's `{{.Value}}`, and `printf "%v"` of it, print the same rounded number; `printf` with a number verb gets the exact reading, so `{{printf "%.1f" .Value}}` behaves as it always did. A widget's own `label_template` gets the rounded value, the one the widget sends: `{{.Value}}` there prints 88.42, and a `printf` with fewer places formats that number, so a reading of 13.496 goes out as 13.5 and `{{printf "%.0f" .Value}}` shows 14.

`trend` draws a sparkline. The plugin keeps the last 48 readings of a widget in memory and sends them alongside the current value, so the chart comes from the poll history rather than a range query. At a 60s interval it fills in 48 minutes. The widget shows up on the second poll, not the first, because two samples is the least the server accepts for a line. Bounds behave differently here than on the other templates: `content.min_value` and `content.max_value` are optional chart limits, and without them the chart auto-scales. Trend needs `query` rather than `query_all` - there is one sample buffer per widget, so a fan-out has nowhere to keep per-series history.

A repeated reading is only recorded once a minute, or once per poll interval if that is longer. Without that, a widget polling every 5s would flush 48 minutes of real history out of the buffer in four and leave you looking at 48 identical dots. A reading that actually moves is always recorded immediately.

`countdown` is the only template with no query. Set `content.end_date` to an RFC 3339 timestamp, optionally `content.start_date` and `content.expired_text`, and the phone counts down on its own with no further pushes. Nothing polls it, so `stale_after` is rejected on a countdown.

`stale_after` is how many seconds after the last update the app starts dimming a widget as out of date (60 to 604800, blank for never). Setting it also arms a heartbeat: the last published content is re-sent every `max(30s, stale_after/2)`, which the server records as a touch rather than a push, so a metric that sits flat for hours does not make the widget look dead and does not cost you a notification either. The window has to be at least three times the poll interval. The heartbeat fires on a poll tick, so the longest gap between two refreshes is half the window plus one interval; at three the gap stays comfortably inside the window, whereas at two it would land right on the edge and dim the widget once a cycle.

`content.style` picks the look on any template: `standard` is the default design, `bold` a different layout for the same data, and `classic` the design from before the widget redesign. `content.style_by_size` sets it for one size and wins over `style` there, e.g. `{"large": "bold"}`; the keys are `small`, `medium`, `large` and `lock_screen`, which covers every Lock Screen size (Android has no Lock Screen widgets and ignores it). A `stat_list` also takes `content.density`, the app's Row Density (`auto`, `compact` or `comfortable`), and `content.density_by_size` with the same keys; any other template refuses both. In the form the per-size ones sit under Override per size.

Whatever is set here beats the pick made for that widget in the PushWard app. Leave a field out (Not set in the form) and the app's pick applies, Standard and Auto if nobody picked one. Going back to Not set does clear a value the plugin sent earlier: saving restarts the widget engine, which re-creates every widget, and a create without the key drops the stored one. Case does not matter, and an unknown look, size or density is refused when the config loads rather than when the server sees it.

Any template can render its subtitle as a live timer via `content.subtitle_timer` (`{"date": "<RFC 3339>", "style": "timer"` or `"relative"}`), and a `stat_list` row takes the same object as a per-row `timer`. The static `subtitle` and row `value` stay behind them as the fallback. No form fields for these yet, so set them in the JSON view.

A `stat_list` row can also follow its data, again from the JSON view only. `value_by` names a label, and every series the row's query returns lands in `.Values` under that label's value, so one row can carry two readings: `5h {{printf "%.0f" .Values.five_hour}}% · 7d {{printf "%.0f" .Values.seven_day}}%`. A key the query did not return renders as 0, and a row whose query returns none of them shows `missing_value`. A key that is not a plain identifier (`5h`, `five-hour`) needs `index .Values "5h"`. `label_template` renders the row's label from the same data on every poll, with `.Labels` holding the first series' labels; `label` takes over when it renders empty, so write `{{with .Labels.account}}Reset {{.}}{{end}}` rather than letting a missing label leave a bare `Reset`. Both the label and the value are cut to 32 characters, the server's limit, and a `missing_value` longer than that is refused when the config loads.

A row `timer` can take `"from_value": true` in place of `date`: the polled value is read as Unix seconds and the row counts down to it. Use `bottomk(1, ...)` rather than `min(...)` to pick the earliest of a set of reset times, since `min` drops the labels the label template needs. The row costs a push when the target moves, not every poll. Older clients without timers show the value instead, and `{{clock .Value "Europe/Warsaw"}}` renders that as a time of day in the zone you name (`14:35`, with the date in front when it is not today). Leave the zone out and you get UTC: Grafana starts plugins without the host's `TZ`.

`battery`, `schedule` and `flow` exist on the server but not here. Each needs several independent readings in one payload - per-device charge levels, an hourly price curve, the four sides of an energy flow - which one query per widget cannot express. Use the REST API or the Home Assistant integration for those. `heatmap` is missing for a similar reason: it takes 7 to 154 daily values in one push. Send it through the REST API, or track a sensor with the Home Assistant integration's heatmap widget (0.58.0 and later).

### Before you add a trend or countdown widget

These two templates need the PushWard iOS app **1.6.0 or newer**, and the failure on an older build is not a graceful one. The app decodes its widget list in one pass, so a single entry using a template it does not know makes **the entire widget list unavailable** - not just the new widget. Every other widget on that device stops rendering with it.

The app cannot recover on its own, and there is no in-app way to delete the widget that caused it. The fix is to remove the widget from this plugin's config and delete it through the API (`DELETE /widgets/{slug}`), or to update the app.

So: update the app on every device signed into the account before adding one, and remember that includes anything you do not check often, like a spare iPad or a family member's phone. The plugin does not block the choice, because it has no way to see what app version your devices run.

## Delivery metrics

The backend counts what it delivers: alerts received, activities created, pushes sent, and delivery errors. The Overview page shows the current values. Nothing to configure, and no datasource involved.

The counters reset when Grafana restarts the plugin's backend process. If you want history rather than a live count, they are also exported in Prometheus format at `/metrics/plugins/pushward-alerts-app` as `pushward_alerts_received_total`, `pushward_activities_created_total`, `pushward_pushes_sent_total`, and `pushward_errors_total`, so you can point an existing scrape job at them. That is optional and nothing in the plugin depends on it.

## Provision (GitOps)

Everything the Configuration page and Connect wizard set can live in git and be provisioned from files, so a fresh Grafana comes up already wired. This repo ships an example under `provisioning/plugins/`.

- App settings via `provisioning/plugins/apps.yaml`: an `apps:` block with `jsonData` for the config and the `widgets` array, `secureJsonData.apiKey` for the `hlk_` key, and `secureJsonData.webhookToken` for the webhook token below.
- Datasource via `provisioning/datasources/*.yaml`.
- The webhook contact point via `provisioning/alerting/*.yaml`, posting to `/api/plugins/pushward-alerts-app/resources/webhook` with `authorization_scheme: Bearer` and the webhook token as `authorization_credentials`.

The webhook token belongs to a service account named exactly `pushward-alerts-webhook` (the Viewer role is enough), made in the same organization with Terraform or the Grafana API. The webhook takes alerts only from that account, and refuses every alert while `secureJsonData.webhookToken` is empty, so set the same token in both places. A setup that leaves either one out gets a 403 for each alert, which shows as a failing contact point in Grafana Alerting and as a `refused a webhook call` warning in the plugin's log.

A contact point that posts with another service account's token works once that account's login is listed in `jsonData.webhookLogins`, for example `webhookLogins: [sa-1-my-contact-point]` (Grafana names a service account `sa-<org id>-<name>`). A listed login needs no `secureJsonData.webhookToken`. The list is empty by default, and only an org Admin can change the plugin settings. The Configuration page keeps the list when you save it.

Two caveats. Provisioning writes the settings row but does not run the plugin's first-run backend logic, so after a deploy hit `GET /api/plugins/pushward-alerts-app/resources/healthz` once to spin the backend up. And provisioned settings re-apply on every restart, so the file wins over any later UI edit. Keep the key out of git with `$__env{VAR}` interpolation in `secureJsonData`.

## Signing

Shipping unsigned is the reason every install needs the allowlist step above. There are two ways to drop it, both in [`DISTRIBUTION.md`](./DISTRIBUTION.md):

- Private signature: self-service, no Grafana review. It signs the build for specific instance root URLs, and those instances then load it without the allowlist. It is pinned to the URL, so you re-sign when the URL changes and it does nothing for other users.
- Community catalog signature (later): Grafana reviews the plugin once, then CI signs each release with your own access-policy token. Users install from the catalog with no manual steps, and it is the only path that works on Grafana Cloud.

## Develop

```bash
bun install
bun run dev                  # watch-build frontend
mage -v build:linuxARM64     # build backend (rerun after pkg/ edits)
docker compose up            # dev Grafana at http://localhost:3000
```

The backend loops the alert webhook back into its own `/resources/webhook` so the timeline is built inside Grafana, where the datasource is reachable. It imports the shared PushWard wire contract from `pushward-integrations` rather than redefining the JSON, because the snake_case REST vs camelCase APNs split is the number-one source of contract bugs. See [`DISTRIBUTION.md`](./DISTRIBUTION.md) for the signing and release flow.

## License

Apache-2.0.
