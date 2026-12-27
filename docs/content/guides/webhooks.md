---
title: Webhooks
description: >-
  Send file and folder changes from a FileMonk project to another system, check
  the signature, and handle retries, replays, and private addresses.
---

# Webhooks

A webhook sends a request to your system when a file or folder in a project
changes, so you do not have to poll the API.

!!! warning "What leaves FileMonk"
    Each request holds the name and path of the file or folder, and the name of the
    person who made the change. It also holds the size, the expiry date, and the IDs
    of the project, the person, and the file. It never holds file contents, email
    addresses, IP addresses, or share links.

## Turn webhooks on

Webhooks are off by default. The person who runs the server sets two things in the
[configuration](../configuration.md#webhooks) and restarts it:

```huml
settings::
  encryption_key: "<output of: openssl rand -base64 32>"

webhooks::
  enabled: true
```

If the server already has an encryption key, keep it. The key protects the signing
secrets in the database.

## Add a webhook

You need the project **Admin** role, or a custom role with **Manage webhooks**.
Personal workspaces have no webhooks.

1. Open the project menu (**⋮**) and select **Webhooks**.
2. Select **New webhook**. Enter the address and choose the events.
3. Copy the signing secret into your receiver before you select **Done**. FileMonk
   shows it once.

A project can have five webhooks. The address must use HTTPS and be public, unless
the server [allows private addresses](#reach-a-private-address).

## Event types

| Event | Sent when |
| --- | --- |
| `file.uploaded` | A new file arrives, also through a share link or WebDAV |
| `file.version_created` | A file is replaced, or an earlier version is restored |
| `file.renamed`, `folder.renamed` | The name changes and the folder stays the same |
| `file.moved`, `folder.moved` | The item goes to another folder |
| `file.copied` | A file is copied |
| `file.trashed`, `folder.trashed` | The item goes to the trash |
| `file.restored`, `folder.restored` | The item comes back from the trash |
| `file.purged`, `folder.purged` | Someone deletes the item from the trash for good |
| `folder.created` | A folder is created |

A change to a folder sends one event for the folder, and none for what is inside.
Nothing is sent when a file expires or when FileMonk empties old trash. Use
`expires_at` in the upload event to know when a file expires.

## The request

FileMonk sends a `POST` with these headers:

```http
Content-Type: application/json
User-Agent: FileMonk-Webhooks
webhook-id: 7d5f2f0e-3a0b-4d5c-9a55-0c1f8f1f6f42
webhook-timestamp: 1798363812
webhook-signature: v1,K5oZfzN95Z9UVu1EsfQmfVNQhnkZ2pj9o9NDN/H/pI4=
```

and this body, here with line breaks added:

```json
{
  "version": 1,
  "id": "7d5f2f0e-3a0b-4d5c-9a55-0c1f8f1f6f42",
  "type": "file.uploaded",
  "timestamp": "2026-12-27T09:30:12.418203Z",
  "data": {
    "project": {
      "id": "0b7c4c0e-5e0f-4a53-8a3e-6f2f6f0f9a11",
      "slug": "reports"
    },
    "actor": {
      "type": "user",
      "id": "4f1d2c3b-9a8e-4c7d-b6a5-1e2f3a4b5c6d",
      "name": "Priya Nair"
    },
    "resource": {
      "type": "file",
      "id": "c2a9e6b4-1d3f-4b8a-9c7e-5f6a7b8c9d0e",
      "name": "q4.pdf",
      "path": "/finance/q4.pdf",
      "size_bytes": 48213,
      "revision_id": "e8b7a6d5-c4f3-4e2d-a1b0-9c8d7e6f5a4b",
      "expires_at": "2027-01-26T09:30:12Z"
    }
  }
}
```

- `id` names the event and is the same on every retry. `timestamp` in the body is
  when the change happened. `webhook-timestamp` is when this request was sent.
- `actor` is `{"type": "share_link"}` for an upload through a public link. `name` is
  missing if the account has none.
- `from_path` is in `resource` after a rename, a move, or a copy, with the old path.
- `size_bytes`, `revision_id`, and `expires_at` are only there when they apply.
- A later release can add fields. Ignore the ones you do not know. `version` changes
  if a field is removed or gets another meaning.

Answer with any `2xx` status within 10 seconds. Do slow work after you answer.

## Check the signature

The signature follows [Standard Webhooks](https://www.standardwebhooks.com/), which
has libraries for most languages. Without one, compute it yourself. This is Python
with only the standard library:

```python
import base64, hashlib, hmac, time

def verify(headers, body, secret):
    """Raise ValueError unless FileMonk sent this body in the last 5 minutes."""
    event_id = headers["webhook-id"]
    timestamp = headers["webhook-timestamp"]
    if abs(time.time() - int(timestamp)) > 5 * 60:
        raise ValueError("too old")
    key = base64.b64decode(secret.removeprefix("whsec_"))
    signed = f"{event_id}.{timestamp}.".encode() + body
    expected = "v1," + base64.b64encode(hmac.new(key, signed, hashlib.sha256).digest()).decode()
    if not any(hmac.compare_digest(expected, s) for s in headers["webhook-signature"].split()):
        raise ValueError("wrong signature")
    return event_id
```

- Pass `body` as the raw bytes you received. JSON that was parsed and written again
  has another signature.
- Reject a request older than 5 minutes, so that nobody can send a recorded one
  again later. Keep the receiver's clock right.
- Store each ID you handled for 30 days, and answer `200` without doing the work
  again if you see it twice. A retry has the same ID, and an event can arrive twice.

## Replace the secret

Open the menu of the webhook and select **Replace secret**. For 24 hours FileMonk
signs with both secrets, and `webhook-signature` holds two signatures with a space
between them. Give your receiver the new secret in that time.

If a secret leaked, replace it twice. The second replacement ends the leaked one at
once.

## Retries and pausing

Changes are sent once a minute, so an event can take a minute to arrive. The order is
not guaranteed.

If your receiver does not answer with `2xx`, FileMonk tries again up to seven times
over about a day. After a failure it also waits before it sends anything else to that
address.

After 24 hours without a success, FileMonk pauses the webhook. Fix the receiver, then
select **Resume**. Changes made while a webhook is off or paused are not sent later.

**Deliveries** lists the last 30 days with the result and the reason. Select **Retry**
to send a failed or unsent one again.

| Reason | What to do |
| --- | --- |
| Receiver answered with an error | Look for the status code in the receiver's log. |
| No answer within 10 seconds | Answer first and do the work after. |
| Redirects are not followed | Enter the final address. |
| Address is not allowed | The name leads to a private address. See below. |
| Secure connection failed | Check the certificate of the receiver. |
| Signing secret cannot be read | The server's encryption key changed. Replace the secret. |
| Queue full | More than 10,000 deliveries were waiting. These events are lost. |

## Reach a private address

FileMonk refuses private, loopback, and other reserved addresses, because anyone who
manages a project could otherwise reach your internal network. To allow some, list
their ranges in the configuration:

```huml
webhooks::
  enabled: true
  allowed_ranges::
    - "10.20.0.0/16"
```

Every project on the server can then reach these ranges, also over plain HTTP. Keep
them small.

To manage webhooks from a script, use the [REST API](../api/overview.md#webhooks).
