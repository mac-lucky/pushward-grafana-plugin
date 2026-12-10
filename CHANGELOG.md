# Changelog

## Unreleased

- Alert pushes now carry the alert's details, the set the PushWard relay sends for a Grafana alert: its name, severity and instance labels, fingerprint, annotations, start time, silence and rule links, and values. The PushWard app uses them to group your Grafana notifications per alert instead of in one group named after whichever alert came last, to mark each one Firing or Resolved and to count the alerts still firing, and the detail gets a Silence button when Grafana sends a silence link. An alert firing on several instances still gets one push when it starts and one when its last instance resolves, and both name the same instance, so the app pairs them.
- Notifications you got before this version carry no details. Once the first one with details arrives, the app lists them apart from the alerts and counts them as firing alerts, all but the resolved ones of alerts with a `summary` annotation. Delete the old Grafana notifications in the app to clear that count.
- A resolved push for an alert without a `summary` annotation now reads "Resolved" followed by the alert name instead of just "Resolved"; without the name the app would mark it Firing.
- With **Retract on resolve** on, pushes carry every detail but the alert name, because the app keeps a removed notification and would show its alert firing for good. With an end-to-end encryption key, pushes carry no details at all, since they would give away what the encryption hides. Either way the app lists your Grafana notifications by thread, as before, and counts the ones sent meanwhile as firing if you turn the setting off later, until you delete them. Turning **Retract on resolve** on or setting a key while an alert fires leaves that alert's earlier notification counted as firing too, until you delete it, and so does turning **Also send a push notification** off then for an alert with a Live Activity, or switching **Live Activities** to **All alerts** with that push off for one without the `pushward_activity` label.
- After a settings save, a Grafana restart or an upgrade the plugin no longer knows which instance its earlier firing push named. So each instance that was already firing then adds a resolved notification to the app's list when it resolves, without a push, at most 32 per alert, and each one counts toward your plan's notifications. After a Grafana restart that includes instances that started firing before Grafana first called the plugin, which is often with the next alert. An alert without a Live Activity that resolves after such a restart now gets its resolved push (before, nothing was sent), an alert whose Live Activity was ended from the Activities page gets the silent resolved notification, and one dropped after the stale timeout gets its resolved push.
- An alert without an `alertname` label that resolves after the plugin stopped tracking it is now ended and answered even when another alert without a name fires in the same webhook. Before, its Live Activity stayed up.
- **Send test notification** now pushes a sample alert, `PushWard test`, the way your alert pushes go out, and adds its resolved notification right after without a push, so the app does not count the test as a firing alert. Each press is two notifications on your plan. If PushWard refuses the second one, say because the press used up your plan, the Connect page tells you, and the app counts that test as firing until a later press goes through. With an encryption key a press is one encrypted push without alert details, and like every encrypted Grafana notification it counts as firing whenever the app groups your Grafana notifications by alert.
- A firing push that reaches PushWard after its alert has already resolved (the resolve came in while the plugin was still creating the Live Activity) is now followed by a resolved notification without a push, so the app does not show that alert firing. That holds when the alert fired again on another instance in the meantime too.

## 0.19.0

- The Activities page names a code or a queue Live Activity and shows its icon, for ones sent to your account from the API, the CLI or another integration. The plugin itself does not send either. It needs the PushWard app 1.34.0 on iPhone, iPad and Mac, or 1.8.0 on Android, to show a code or a queue; older apps show them as a plain card with its progress.

## 0.18.1

- Widget values go out rounded. A gauge that showed 88.42464668357734 on the Widgets page and on your phone now shows 88.42. A value keeps two decimal places and at least three significant digits, so 0.0042 does not turn into 0. A widget that updates on change is pushed only when the rounded number changes. In a stat row, `{{.Value}}` and `{{printf "%v" .Value}}` print the same rounded number, and a large one in full (1234567, not 1.234567e+06); `printf` with a number verb such as `%.1f` still gets the exact reading. A widget's own `label_template` gets the rounded value. Timeline values are rounded the same way, to more places when the timeline's **Decimals** setting asks for more than two.
- The widget form on the Configuration page fits a phone. Its Query field was wider than the screen, so phone browsers zoomed the whole page out. On a phone the Widgets table leaves out the slug, and the Activities page keeps an activity's name, state and actions and a delivery's time, alert, action and result, instead of scrolling the other columns out of sight. Tap or hover a delivery's result to read its detail, such as why it failed.
- Viewers can open the Overview and Connect pages again. 0.18.0 put every page behind the Editor role, though the status those two show holds no secret. The Activities and Widgets pages still need Editor.
- A burst of alerts is no longer turned away. Past the 16 webhooks the plugin works on at once, up to 256 more now wait their turn. Before, one that found no free slot within 5 seconds was answered 503, and Grafana only sent it again at the next group interval.
- A contact point you set up by hand with another service account's token can deliver again: an org Admin lists that account's login in `jsonData.webhookLogins`, for example `sa-1-my-contact-point`. A listed login needs no `secureJsonData.webhookToken`. The list is empty by default, and the Configuration page keeps it when you save; the Provision (GitOps) section of the README has an example.
- With **Also send a push notification** on, an alert now gets its push even when PushWard refuses to create its Live Activity. Before, the refused activity took the push with it. That push has no link to an activity. Every time Grafana sends the alert again the plugin tries the Live Activity once more, and it does not push a second time while the alert keeps firing, whether the activity then works or not. After the alert resolves, its next firing is pushed again. A resolve that overtakes one of those retries is no longer followed by a late firing push.
- Widgets come back by themselves when the widget engine fails to start, for example because PushWard could not be reached as Grafana started. Before, every widget stayed off until the next settings save. The plugin tries again after 30 seconds and waits longer after each failure, up to 10 minutes. It gives up only when PushWard's answer would not change: a rejected API key, the account's widget limit, or a similar refusal.
- When PushWard refuses the API key, the Activities and Widgets pages say so, or show what PushWard answered. Before, they passed PushWard's 401 or 403 on, Grafana took it for a problem with your own login or role, and the reason never showed.
- **Silence** on the Activities page no longer silences the wrong rule. For a Live Activity the plugin was not tracking, for example after a settings save or a restart, it looked the alert up by the activity's name, also for activities other integrations sent to the same account, and silenced an unrelated rule or nothing. Only activities this plugin created get that lookup now; the others show Silence greyed out.
- A timeline's series whose names run past 32 characters and start the same no longer merge into one line. A long name keeps its first 27 characters, then an ellipsis and 4 characters that tell it apart. Names that fit are unchanged.
- The check that ends a Live Activity when Grafana no longer lists its alert as firing (it catches a resolve that never arrived) now asks Grafana once a minute for all firing alerts, instead of once a minute per alert. Without the `externalServiceAccounts` feature toggle it has no token to ask with, so it now stays off; before, it sent those requests anyway and logged a warning for every alert, every minute. A minute in which Grafana's list cannot be read in full is skipped instead of guessed at, and alert names with quotes or backslashes are now found.

## 0.18.0

- The plugin's backend now checks who is calling. Until now any signed-in Viewer, and anyone on a Grafana with anonymous access, could post made-up alerts to the webhook and push them to your devices, end any Live Activity on your PushWard account, send test pushes, and read your activities and widgets. Now the webhook takes alerts only from the `pushward-alerts-webhook` service account the Connect wizard creates, so the contact point Connect set up keeps delivering without running Connect again. The pages need the Editor role, and sending a test or ending a Live Activity needs Admin. Only the role in the organization counts, so a Grafana server admin who is a Viewer or Editor there needs the Admin role in it to send a test or end an activity. A Viewer who opens a page sees a message saying which role it needs. A contact point you set up by hand with another service account's token stops delivering; run Connect, or point it at the `pushward-alerts-webhook` token. The webhook also refuses every alert until the plugin holds that token in `secureJsonData.webhookToken`, which Connect sets. If you provision the plugin and the contact point from files and never ran Connect, create a `pushward-alerts-webhook` service account and put its token both in `secureJsonData.webhookToken` and in the contact point before you upgrade; the Provision (GitOps) section of the README shows how. A refused alert fails the contact point in Grafana Alerting and logs `refused a webhook call` with the reason.
- At most 16 alert webhooks are worked on at once. One that finds no free slot within 5 seconds is answered 503, and Grafana sends it again at the next group interval.
- A resolve that arrives after a settings save or a restart of the plugin now ends the alert's Live Activity. Before, the activity stayed red until PushWard's stale timeout (24 hours by default) because the new plugin instance did not know about it. With **Also send a push notification** on and **Retract on resolve** off, the resolved push goes out too. The ended activity keeps the last value it showed. When PushWard refuses that end, the delivery log shows it as a failed resolve. If the alert's other instances are still firing, their activity ends as well and comes back the next time Grafana sends them.

## 0.17.0

- The Activities and Widgets pages name a checklist Live Activity or a heatmap widget and show its icon, for ones sent to your account from the API, the CLI or another integration. The widget builder does not create heatmaps: a heatmap needs one value per day, which a single Grafana query does not give.

## 0.16.0

- Widgets: pick a look for each widget in the builder and in provisioned config. `style` takes `standard`, `bold` or `classic`, and `style_by_size` sets it for one size (`small`, `medium`, `large`, `lock_screen`). A stat list also takes `density` and `density_by_size`. A look you set here wins over the one picked in the app; leave it empty to keep the app's pick. It needs PushWard 1.30 or later on iPhone and iPad, or 1.4 or later on Android; older apps ignore it.

## 0.15.2

- Retract on resolve: a resolve that overtakes its own firing push now still retracts it, or sends the Resolved push, when the retract queue is full or a queued retract fails. Before, it sent nothing and the firing notification stayed up.

## 0.15.1

- Retract on resolve: an alert that ends without a resolved push to fall back on (the stale sweep, ending it from the Activities page, a resolve after a settings save restarted the plugin) now has its retract queued and sent at the pace PushWard's rate limit allows, instead of losing every retract past the first few. A queued retract is given up after 2 minutes, and one dropped when the plugin stops is written to the delivery log.
- A resolve that arrives after the plugin already ended the alert no longer retracts it a second time, and no longer takes back the Resolved push that stays up while the Live Activity could not be ended.
- An alert that fires again cancels a retract of its earlier end that is still waiting, so the retract no longer takes the new notification down. A resolve that sees its alert fire again in another webhook before it starts its retract sends neither the retract nor the Resolved.
- A payload that resolves several alerts sharing one notification retracts it once.

## 0.15.0

- New setting **Retract on resolve** under **Also send a push notification**, off by default. When the last instance of an alert resolves, its push notification is taken off your devices instead of a "Resolved" push replacing it. If PushWard could reach no device, the retract fails, or the Live Activity still shows the alert firing, the "Resolved" push goes out as before. An alert that ends without a resolve (the stale sweep, ending it from the Activities page, or a resolve after a settings save restarted the plugin) has its notification taken back too. It works on PushWard 1.20 or later on iPhone, iPad and Mac and on Android; Apple Watch and an app that was force-quit keep the notification. Alerts without an `alertname` label share one notification, so resolving one takes the others back as well.

## 0.14.2

- The backend is now built with Go 1.27; nothing changes in how the plugin looks or behaves.

## 0.14.1

- Dependency updates only; nothing changes in how the plugin looks or behaves.

## 0.14.0

- A `stat_list` row can now show more than one number, and follow what its query returns. Set `value_by` to a label and every series the query returns reaches the value template as `.Values`, keyed by that label, so one row can read `5h 12% · 7d 69%`. `label_template` names the row from the series' labels on every poll, for example after whichever account a `bottomk(1, ...)` query picked. A row `timer` with `"from_value": true` counts down to the time the query returns, read as Unix seconds, and `{{clock .Value "Europe/Warsaw"}}` prints that time for apps without timers. All of it is set in the JSON view; rows without these fields work as before.
- A row value or label longer than PushWard's 32-character limit is cut instead of being refused by the server. A `missing_value` over the limit is reported when the config loads, before anything is sent.

## 0.13.0

- On a paid PushWard plan, a firing alert's timeline keeps filling until the alert resolves, instead of showing one point when it starts and one when it ends. Finding the rule's query used to take the `externalServiceAccounts` feature toggle or a `pushward_query` annotation. The plugin now reads the rule with the service account the Connect wizard created. If the rule queries the datasource picked under **History datasource**, the activity opens with the **History window** already drawn (30 minutes by default) and gets a new point every **Poll interval**. Rules on any other datasource, Loki for example, repeat the last value Grafana sent at the same interval. That draws a flat line, which moves only when Grafana sends the alert again. If several instances fire under one alert name, the line follows whichever one Grafana sent last.
- Each of those points is one Live Activity update. The free plan has 250 a month, and polling would use them up in about two hours, after which even the update that closes the activity would be refused. So on the free plan the plugin does not poll. The timeline gets a point when the alert starts, whenever Grafana sends it again, and when it resolves. It still opens with the history window drawn if the rule's query is on the history datasource. If PushWard refuses an alert's updates partway, for example because the month's updates are used up or the activity is gone, its polling stops until Grafana sends the alert again.
- Swiping a firing alert's Live Activity away no longer brings it back within a poll interval. It comes back when Grafana sends the alert again, which happens every 4 hours with the default notification policy.
- A timeline no longer starts over when Grafana sends a still-firing alert again.
- When the rule's query isn't polled, the timeline shows that query's value as one line, instead of one line per expression step (`A`, `B`, `C`), as long as Grafana includes the query's value in the alert.

## 0.12.0

- New setting **Live Activities**: **All alerts** (the default, same as before) or **Only labeled alerts**. With the second, only alert rules labeled `pushward_activity="true"` get a timeline Live Activity. A `pushward_activity="false"` label keeps a rule out of Live Activities under **All alerts** too. Alerts without a Live Activity still reach you as a push notification when they fire and when they resolve, even with **Also send a push notification** off, so you can route everything to PushWard and keep the Lock Screen for the alerts you care about. The push follows the **Notification priority** and **Repeat until acknowledged** settings, which the Configuration page now also shows when **Only labeled alerts** is picked.

## 0.11.1

- Encryption works with an organization's integration key since PushWard turned it on for organizations on 2026-10-13, and older plugin versions pick that up too. Paste the organization's encryption key, which your admin creates and hands out, not the one under your own Settings in the app. Members add it in PushWard 1.18 or later under Settings > End-to-End Encryption > Organization Keys; a member without it sees the push locked on 1.17 or later, on older apps as a placeholder. What changes in this release is the wording if PushWard ever switches it off again: alerts still arrive without their text, as since 0.10.1, but they and the test notification on the Connect page now say "PushWard has not enabled encryption for organizations yet" instead of claiming organization keys cannot encrypt.

## 0.11.0

- New setting **Priority from severity**, off by default. When on, an alert's Live Activity priority comes from its severity label instead of **Priority**: critical alerts get 10, info and `none` alerts 1 (or **Priority**, if that is lower), and warning alerts, unknown severities and alerts without the label keep **Priority**. If a more severe instance starts firing under the same alert name, the activity goes up to its priority. The priority does two things: PushWard pushes the lowest-priority activities off first when your account runs out of Live Activity slots, and iOS ranks activities by it in the Dynamic Island and Smart Stack. Both count every app and integration on your account, so turning this on can move your Grafana alerts above or below activities that do not come from Grafana. With the setting off, every activity gets **Priority**, as before.
- The severity label is matched in any case, so `severity=Critical` gets the critical color and icon rather than the default severity's. Alerts with `severity=none` are shown as info.

## 0.10.1

- With an organization's integration key and an encryption key both set, alert push notifications were dropped, because PushWard cannot encrypt for organizations. They now arrive without the alert text, saying "Encryption is not available for organization keys", the same way an invalid key is handled. The test notification on the Connect page reports the problem rather than sending a placeholder. Remove the encryption key, or switch to a personal integration key, to get the full text back.

## 0.10.0

- The alert push can repeat until someone acknowledges it. Turn on **Repeat until acknowledged** under the push notification settings and the firing push comes back every 5 minutes until you tap Acknowledge on any of your devices, for an hour at most. Both are adjustable: 30 seconds to an hour between repeats, up to 3 hours in total. Resolving the alert, or ending its activity from the Activities page, stops the repeats before the resolved push arrives. Turning the switch off does not stop repeats already running; they stop on Acknowledge or when they expire. Not available with Silent priority. PushWard allows 25 repeating notifications per account at once; past that the alert is still sent, just once.
- End-to-end encryption for the push notifications. Paste the key from Settings > End-to-End Encryption in the PushWard app and the plugin encrypts the title, subtitle and body of every push it sends; the Configuration page shows the Key ID so you can check it matches the app. Devices need PushWard 1.17 or newer and the same key, otherwise they show a placeholder. The timeline Live Activity is not encrypted. If the saved key turns out to be invalid, alerts still arrive but without their text, and the Overview and Configuration pages say what is wrong.
- The test notification on the Connect page is encrypted when a key is set and names the Key ID it used.

## 0.9.1

- Dependency updates only; nothing changes in how the plugin looks or behaves.

## 0.9.0

- `approval` activities are listed with a proper name and icon in the Activities table now, instead of the raw template id. Like the templates added in 0.8.0, they come from outside the plugin - a direct API call, a Home Assistant card - and the plugin only lists them.

## 0.8.0

- The optional companion push notification now opens the timeline it belongs to instead of the app's inbox.
- The Activities page shows all three activity states. A preempted activity - one iOS evicted to free a Live Activity slot, which the server promotes back automatically when a slot frees - used to render with a green "ongoing" badge; it is now orange with an explanation on hover, and it keeps its End and Silence actions, because it is still live.
- `generic`, `steps`, `alert`, `board`, `log` and `media` activities are listed with proper names and icons in the Activities table now, instead of the raw template id. These come from outside the plugin - a Home Assistant card, a direct API call - which is why the plugin never had rows for them.

## 0.7.1

- Maintenance release: Grafana packages updated to 13.2.0 and the frontend moved to React 19. No functional changes; Grafana 12.3 or newer is still supported.

## 0.7.0

- Two new widget templates. `trend` draws a sparkline from the plugin's own rolling buffer of the last 48 polls, so you get a chart without a range query; it appears after the second poll and takes optional `min_value` / `max_value` as chart bounds. `countdown` has no query at all - give it an `end_date` and the phone counts down on its own. Both need the PushWard iOS app 1.6.0 or newer. Update every device on the account first: an older app cannot decode the new templates, and one entry it cannot decode makes its entire widget list unavailable until the widget is deleted through the API.
- New `stale_after` field (60 to 604800 seconds) for how long iOS waits before dimming a widget as out of date. Setting it also starts a heartbeat that re-sends the last published content at half that interval, which the server records as a touch rather than a push, so a metric that sits flat for hours no longer makes the widget look dead and costs you no notifications. It must be at least three times the poll interval.
- A widget subtitle, or any `stat_list` row, can render as a live timer that ticks on the device instead of on a poll. JSON view only for now.
- `battery`, `schedule` and `flow` widgets are listed with proper names and icons on the Widgets page now, though the plugin still cannot create them - one query per widget cannot supply the several readings they need.

## 0.6.0

- Optionally send a normal push notification alongside the timeline Live Activity when an alert fires and resolves, with a Silent / Normal / Critical priority. Silent is a quiet Lock Screen entry, Normal alerts as usual, and Critical breaks through Focus and silent mode (needs the critical-alert entitlement on your PushWard account, otherwise it is delivered as time-sensitive). Off by default; the priority applies to both the firing and resolved push.

## 0.5.0

- Delivery counters (alerts received, activities created, pushes sent, errors) now show on the Overview page with no setup. They were previously registered in a way the plugin SDK never exported, so nothing surfaced them.
- The same counters are exported in Prometheus format at `/metrics/plugins/pushward-alerts-app` if you want to keep history across restarts.
- Removed the bundled `PushWard Delivery` dashboard. Its panels needed a Prometheus scrape job against Grafana's own metrics endpoint, so it showed "No data" out of the box; the Overview page replaces it.

## 0.3.0

- Silence a firing alert's rule from the Activities page (uses your Grafana session).
- End a running Live Activity from the Activities page.
- Alert-rule action links: open the matching activities, or pre-fill the pushward_query annotation for a rule.
- Form-based widget editor alongside the raw-JSON view.

## 0.2.0

Initial release.
