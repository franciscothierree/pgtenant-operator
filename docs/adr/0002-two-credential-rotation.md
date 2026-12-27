# 0002. Rotation with two login roles

Status: Accepted

## Context

Changing the password of the role an application uses (`ALTER ROLE ...
PASSWORD` in place) opens a window: from that statement until the application
has read the new Secret, every new connection it opens is refused. Secret
volumes are refreshed by the kubelet with a delay, so the window is not small.

## Decision

A `DatabaseRole` named `app` owns three PostgreSQL roles
(`internal/controller/databaserole_controller.go`, `credentials.go`):

- `app`: a `NOLOGIN` group role that holds all the grants;
- `app_a` and `app_b`: login roles, members of `app`, configured with
  `ALTER ROLE ... SET role TO 'app'`. Sessions act as `app`, so every object a
  tenant creates is owned by the group and reachable from both login roles.

Only one login role is in the Secret at a time. `app_b` is created at the
first rotation. A rotation runs in this order (`syncCredential`):

1. generate a password and set it on the login role that is **not** in the
   Secret;
2. switch the Secret to that login role;
3. once `spec.rotation.gracePeriod` (default 5m) has elapsed, set the previous
   login role to `NOLOGIN PASSWORD NULL`. Sessions already open are not
   terminated.

The rotation state is stored on the Secret itself, in annotations:
`pgtenant.dev/rotated-at`, `pgtenant.dev/rotate-request` (last honoured value
of the request annotation), `pgtenant.dev/previous-retired` and, while a
request is postponed, `pgtenant.dev/rotate-deferred`. A rotation is
due when `rotated-at + spec.rotation.interval` has passed, or when the
`pgtenant.dev/rotate` annotation of the `DatabaseRole` holds a value different
from `rotate-request`.

## Consequences

- At every instant the credential in the Secret authenticates, and so does the
  one the application read before the rotation, for the grace period.
- An interruption between steps 1 and 2 leaves the Secret pointing at a
  credential that still works; the next pass redoes step 1 with a new
  password. Proven by "converges after a crash in the middle of a rotation,
  without ever invalidating the Secret" in
  `internal/controller/failure_test.go`.
- The application must re-read the Secret within the grace period (mounted
  volume, or a restart). After it, new sessions with the old credential are
  refused.
- A restarted or newly elected operator resumes from the Secret, which it
  reads from the API server and not from the informer cache, so that it never
  decides on a copy older than its own last write.
- The Secret annotation `pgtenant.dev/previous-retired` says whether the
  other login role may still be in use. It is `true` from the start for a
  first credential, and after the grace period of a rotation.
- A rotation asked for while the previous login role is still within its
  grace period (a second `pgtenant.dev/rotate` in a row) is postponed to the
  end of that period, with a `RotationDeferred` event: rotating at once would
  give a new password to a login role that applications may still be using.
  The event is emitted once per request: the Secret annotation
  `pgtenant.dev/rotate-deferred` records the request already announced and
  is removed by the rotation.
- A deleted Secret is rebuilt with a new password on the login role that is
  not in use, so whoever still holds the lost credential keeps the grace
  period. PostgreSQL decides when only one login role is open. When both are
  (a rotation is within its grace period), `status.activeUsername` says which
  one was published last. This is the only decision that reads status. It is
  read from the API server, since the informer cache can still hold the copy
  from before the rotation. If the operator died between the Secret switch
  and the status write, that status is stale and the holder of the lost
  credential loses the grace period. In that same case the older of the two credentials is cut short:
  with a Secret deleted during a grace period one of the two has to go.
  Proven by "rebuilds a Secret deleted during the grace period on the older
  login role, keeping the lost credential valid" in
  `internal/controller/rotation_test.go`.
- Two extra roles per tenant, and `pg_stat_activity.usename` shows `app_a` or
  `app_b`, not `app`.

## Alternatives rejected

- One role, password changed in place: the window described above.
- One role and `VALID UNTIL`: a role has a single password, so two cannot
  overlap.
