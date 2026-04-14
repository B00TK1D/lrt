# lrt

Quick and simple tool for getting discord alerts when JSON data changes.

## Usage
1. Set discord bot token, poll interval, and list of API endpoints (each returning JSON) in `config.yaml`
2. Create any desired pre-staged alerts in `alerts.yaml` (both alerts and endpoints can also be added with slash commands)
3. Run `go run .` to start the bot
4. Add new alerts with `/alert` or endpoints with `/endpoint`, use `/info` to list current data, and reply to any alert message with `stop` to pause that alert

## Alert syntax
Alerts have three components: a trigger, a template, and targets:

**Trigger**

Trigger is an expr-lang expression that receives a struct in the following format:
```json
{
  "new": {
    "test": {
      "count": 0
    }
  },
  "old": {
    "test": {
      "count": 1
    }
  },
}
```


If the trigger expression evaluates to any true/non-zero/non-empty value, the alert will be sent.
For example, the trigger `new.test.count > old.test.count` will send an alert whenever the `count` field of the `test` endpoint increases.

**Template**
The template is a string that can contain any Go template syntax, and has access to the same struct as the trigger.
For example, the template `Count increased from {{ .old.test.count }} to {{ .new.test.count }}` will produce a message like `Count increased from 0 to 1` when the alert is triggered.

**Targets**
Targets are either a Discord channel ID or a named path in the format `guildName.categoryName.channelName`, where `*` can be used as a wildcard

## Slash commands

- `/alert` - Add a new alert with the specified name, trigger, template, and targets
- `/endpoint` - Add a new endpoint with the specified name and URL
- `/info` - List all current endpoints and alerts with their details

By default, alerts created with a slash command are linked to the source channel of the command.

Additionally, replying to any alert message with `stop` will pause that alert, preventing it from sending further messages until it is manually resumed in the code or with a future slash command.
