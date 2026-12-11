# In-app notification feed — one recipient's copy per row. A plugin or
# the server produces the notice; a person reads it in a NotificationList
# widget and taps its button to land on the page or widget the notice is
# about. Server-wide notices are fanned out at creation into one row per
# user sharing a broadcast_id; a user created after a broadcast does not
# receive it. The table is not @scoped: the recipient is the scope, and a
# server-wide notice crosses tenants by design.

table Notifications {
  id            uuid         pk  default(gen_random_uuid())
  recipient_id  uuid             ->Users.id  filter          "The user this copy belongs to; @personal keys on it"
  scope         enum(server, group, user)  default('user') filter  "Who the notice was addressed to; every row is still one recipient's copy"
  group_id      uuid         ?   ->Groups.id filter          "The group a group-scoped notice was addressed to; null otherwise"
  broadcast_id  uuid         ?   filter                      "Shared by every copy of one server- or group-wide notice"
  severity      enum(info, success, warning, error)  default('info') filter
  title         text                                         "Headline"
  body          text         ?                               "Supporting line, may be empty"
  icon          text         ?                               "Icon name; empty = the severity's icon"
  action_label  text         ?                               "Button text; empty = no button"
  action_url    text         ?                               "App URL the button opens (#/<page>/<widget>, see glimmer nav); empty = no button"
  source        text         ?   filter                      "Producer: a plugin name, 'system', or a table name (open vocabulary)"
  resource_type text         ?   filter                      "Lowercased table name the notice is about, when any"
  resource_id   text         ?   filter                      "Row id the notice is about, canonical 36-char UUID string"
  read_at       timestamptz  ?   filter                      "Null until the recipient reads it"
  dismissed_at  timestamptz  ?   filter                      "Null until the recipient dismisses it"
  created_at    timestamptz      default(now()) sort         "Feed order, newest first"

  @timestamps
  @personal(recipient_id)
}
