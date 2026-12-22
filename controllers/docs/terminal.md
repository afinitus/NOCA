# Terminal controller

The terminal controller serves HTTPS on port 8002. A single `TerminalService` owns a persistent shell, command lock, output-reader thread, and in-memory operation records. It runs commands with the target service account's OS permissions. It is not a per-request shell sandbox.

For source-level request flow, state ownership, concurrency, and failure handling,
see [Terminal architecture and implementation](terminal-architecture.md).

## Standalone startup and client

Install the shared controller requirements and configure TLS/token files using
[deployment](deployment.md). From `controllers/` in the activated environment:

```bash
export PYTHONPATH="$PWD${PYTHONPATH:+:$PYTHONPATH}"
export TERMINAL_HOST=127.0.0.1
export TERMINAL_USE_RELOAD=false
python terminal_controller/run_server.py
```

Set a reachable listener address instead of loopback for remote clients. On
Windows, use PowerShell's `$env:NAME = 'value'` syntax for the same environment
variables. No graphical session, browser, agent, or model is needed. The process
reads `terminal_controller/config/config.toml` and supported environment overrides;
it does not automatically load a `.env` file.

This client exercises both command routes using the deployment guide's
single-token credential environment:

```python
import os
from pathlib import Path
import ssl
import httpx

trust = ssl.create_default_context(cafile=os.environ["NOCA_SERVICE_TLS_CA_FILE"])
token = Path(os.environ["NOCA_SERVICE_AUTH_TOKEN_FILE"]).read_text().strip()

import time

with httpx.Client(base_url="https://localhost:8002", verify=trust,
                  headers={"Authorization": "Bearer " + token}, timeout=45) as client:
    response = client.post("/command/execute", json={"command": "echo controller-ready", "timeout": 30})
    response.raise_for_status()
    result = response.json()
    if not result["success"]:
        raise RuntimeError(result.get("error") or result["output"])
    print(result["return_code"], result["output"], result["working_directory"])

    response = client.post("/command/execute-async", json={"command": "echo async-ready", "timeout": 30})
    response.raise_for_status()
    operation_id = response.json()["operation_id"]
    deadline = time.monotonic() + 40
    while time.monotonic() < deadline:
        response = client.get("/operation/" + operation_id)
        response.raise_for_status()
        operation = response.json()
        if operation["status"] in {"completed", "failed", "cancelled"}:
            print(operation)
            break
        time.sleep(0.2)
    else:
        raise TimeoutError("Inspect the operation before issuing dependent commands")
```

An asynchronous operation can finish with a failed command result; inspect both
its final status and the nested `result.success`/`return_code`. Stopping the
client's polling loop does not cancel the command.

## Persistent command execution

On Linux and macOS the shell is `/bin/bash --noprofile --norc`; `BASH_ENV` and `ENV` are removed from its environment. On Windows it is PowerShell with `-NoExit -NoProfile -Command -`. Standard error is combined with standard output. An output reader thread feeds a queue.

`POST /command/execute` waits for the result:

```json
{"command":"pwd","timeout":30,"working_directory":"/tmp"}
```

An async lock serializes access to the shell and its output protocol. The command is followed by a unique marker containing its exit status; Bash also reports its working directory. The controller consumes output until the marker, process exit, or timeout. PowerShell command text travels as Base64-encoded UTF-8 inside an ASCII wrapper to avoid redirected-input encoding problems.

Shell variables and environment changes persist between commands. Bash directory changes are reflected in the controller's tracked working directory. Windows does not report a directory in its completion marker; use the working-directory API or request field to keep the controller's path state explicit.

The response contains `success`, `output`, `error`, `return_code`, and `working_directory`. A successful HTTP request can contain a failed command. Inspect `success` and `return_code`. Output is collected as lines; this API is not a byte-preserving binary transport or an interactive PTY.

## Sequential commands and file roundtrip

The following example is for a disposable Linux/macOS terminal-controller
instance. It sets a shell variable, reads it in a later request, writes a uniquely
named text file in an existing target directory, and reads the file back. Set
`CONTROLLER_WORKING_DIRECTORY` to that target-side absolute directory. The file
is left there for inspection; remove it through your normal filesystem tools
when finished. Use the single-token credential environment from deployment.

```python
import os
import ssl
import uuid
from pathlib import Path
import httpx

trust = ssl.create_default_context(cafile=os.environ["NOCA_SERVICE_TLS_CA_FILE"])
token = Path(os.environ["NOCA_SERVICE_AUTH_TOKEN_FILE"]).read_text().strip()

with httpx.Client(base_url="https://localhost:8002", verify=trust,
                  headers={"Authorization": "Bearer " + token}, timeout=45) as client:
    def post(path, body):
        response = client.post(path, json=body)
        response.raise_for_status()
        result = response.json()
        if result.get("success") is False:
            raise RuntimeError(result.get("error") or result)
        return result

    response = client.get("/command/working-directory")
    response.raise_for_status()
    original_directory = response.json()["working_directory"]
    target_directory = os.environ["CONTROLLER_WORKING_DIRECTORY"]
    response = client.post("/command/working-directory", params={"path": target_directory})
    response.raise_for_status()
    try:
        post("/command/execute", {
            "command": "export CONTROLLER_DEMO_VALUE=ready", "timeout": 30,
        })
        result = post("/command/execute", {
            "command": 'printf "%s" "$CONTROLLER_DEMO_VALUE"', "timeout": 30,
        })
        if result["output"] != "ready":
            raise RuntimeError("The shell did not retain the expected value")

        filename = "controller-example-" + uuid.uuid4().hex + ".txt"
        content = "First line\nSecond line\n"
        post("/file/write", {"path": filename, "content": content, "encoding": "utf-8"})
        result = post("/file/read", {"path": filename, "encoding": "utf-8"})
        if result["output"] != content:
            raise RuntimeError("File content did not match")
        print("Created:", target_directory, filename)
        post("/command/execute", {"command": "unset CONTROLLER_DEMO_VALUE", "timeout": 30})
    finally:
        response = client.post("/command/working-directory", params={"path": original_directory})
        response.raise_for_status()
```

The file calls use Python filesystem APIs. Shell metacharacters in file contents
are not executed. The working-directory API changes shared service state;
restoring it is appropriate for a single-client example but cannot isolate
concurrent clients. On Windows, use `$env:CONTROLLER_DEMO_VALUE='ready'`,
`Write-Output $env:CONTROLLER_DEMO_VALUE`, and
`Remove-Item Env:CONTROLLER_DEMO_VALUE` for the three shell commands. File APIs
and the query-parameter form of the working-directory call stay the same.

### Command result examples

For a Bash command `printf 'ready'`, a typical successful response is:

```json
{
  "success": true,
  "output": "ready",
  "error": null,
  "return_code": 0,
  "working_directory": "/tmp"
}
```

For `bash -c 'exit 7'`, the HTTP response can still be 200, with:

```json
{
  "success": false,
  "output": "",
  "error": "Command exited with status 7",
  "return_code": 7,
  "working_directory": "/tmp"
}
```

The subprocess failure does not reset the persistent parent shell. Its variables
and current directory remain for the next request. By contrast, `exit 7` directly
exits that parent shell; a later command starts a replacement and loses its
shell-local state. Avoid interactive prompts, terminal editors, and programs
requiring a PTY: this protocol supplies command text and a completion marker,
not interactive terminal input.

The response joins output lines with `\n` and removes their original line-ending
characters. A command's final unterminated output is preserved before the marker,
but original newline layout is not a binary transport contract. stdout and stderr
are combined, and there is no streaming output endpoint. Detached/background
programs may emit after a command finishes, so their output is not reliably
attributable to that command's response.

## Timeouts and cancellation

The HTTP `CommandRequest` default is 300 seconds. Passing `null` reaches the service's `timeout or 30` fallback. Send an explicit positive timeout for predictable behavior. The command timer starts after acquiring the shared command lock and writing the
command. Queue waiting and preceding directory/session setup are not included.
A caller's HTTP timeout is separate and does not establish that the target
command stopped. With queued work, an HTTP timeout longer than the command's
`timeout` can still expire first.

On execution timeout, the service terminates its shell, clears the output queue, and starts a replacement shell on a later command. This avoids consuming an earlier command's completion marker as a new result. Shell termination is not a documented process-tree containment guarantee for programs that detach or retain inherited descriptors.

`DELETE /operation/{operation_id}` cancels the Python background task and marks the operation cancelled. It does not explicitly kill the shell command. Treat cancellation as an operation-control result, then independently inspect target effects and process state before issuing dependent work. Controller cancellation and the native agent's sandbox command supervisor are different implementations.

### Timeout, cancellation, and shell state

| Event | What is known | What to do next |
| --- | --- | --- |
| Command exits nonzero | Exit status and collected output are returned; the parent shell normally remains alive. | Inspect the failure and shared state before the next command. |
| Execution timeout | The service closes its shell and discards its output queue. Partial output is not returned by the timeout branch. | Inspect target effects, then expect a replacement shell and lost shell variables on the next command. |
| HTTP client stops waiting | The client did not receive a result; there is no general command rollback guarantee. | Poll a known async operation, or inspect the target before repeating synchronous work. |
| Async task cancelled while queued | The task can stop before writing its command. | The record alone does not prove which stage it reached. |
| Async task cancelled after submission | The Python task stops; cancellation does not explicitly terminate/reset the native shell. | Inspect native process state externally before issuing dependent commands. |

For example, sending `{"command":"sleep 30","timeout":1}` to a disposable Bash
service exercises the execution-timeout path. A later `echo ready` starts a new
shell. An earlier exported variable will no longer be present, while files
written before the timeout may still exist. The tracked directory is retained;
if it was deleted, shell initialization falls back to the service user's home.

Cancelling an async operation is materially different from that timeout path.
Cancellation can release the Python command lock while the native command and
its output are still active. There is no cancellation handshake proving that
subsequent commands can safely share that shell. `/operation/cleanup` does not
repair this condition. Use the service's owning process manager and target-side
process inspection when the shell must be stopped or replaced.

## Asynchronous operations

`POST /command/execute-async` returns an `operation_id` immediately. Poll `GET /operation/{operation_id}` for `pending`, `running`, `completed`, `failed`, or `cancelled`, timestamps, elapsed time, and the final command result. `GET /operation/` lists tracked records, including completed records awaiting
cleanup. The status route's `elapsed_time` is current wall time minus
`started_at`, even after completion; use `completed_at - started_at` when you
need a completed operation's duration.

Asynchronous operations still share the same shell and command lock. A record can be marked running while waiting for that lock. Each operation records the working directory at creation, but execution uses shared service state; overlapping directory changes are not isolated per-operation environments. Sequence calls when directory choice matters.

Completed records are cleaned periodically, using the configured cleanup interval.
`POST /operation/cleanup` removes all records with a completion timestamp; it
does not reset the shell, clear environment variables, or cancel running work.
`POST /operation/output` returns the service's last output, not an operation's
stream. `/operation/state` returns working directory, operation count, and shell
liveness as a string in `output`, not a nested JSON state object. These shared
utility endpoints are not per-client progress channels. Records are memory-resident and disappear on service restart. They are not a durable job queue.

### Async admission, queueing, and completion

`/command/execute-async` initially returns an admission object such as:

```json
{
  "operation_id": "<operation-id>",
  "operation_type": "command",
  "status": "started",
  "timeout": 30,
  "message": "Command 'echo ready' started asynchronously",
  "next_steps": "Use GET /operation/<operation-id> to check status"
}
```

`started` is the admission response; polling uses the record states `pending`,
`running`, `completed`, `failed`, and `cancelled`. The background task marks its
record running before acquiring the shell lock. Thus two records can both be
running while only one command has been sent to the shell.

On completion, the poll response contains the original command, timestamps,
operation timeout, working directory captured at creation, and a nested `result`
with command output/status. The nested result's directory can differ from the
creation directory. Use `result.success` and `result.return_code` to assess the
command. `GET /operation/` returns `operations` keyed by ID plus `count`; it
includes finished records until cleanup, so the count is not a count of running
OS processes.

The async route handles `working_directory` by changing the service's shared
directory before scheduling its task. It does not store a private execution
directory for that task. For example:

1. Request A sets `/tmp/a` and is queued behind another command.
2. Request B sets `/tmp/b` before A obtains the shell lock.
3. A executes against the then-current service directory, which can be `/tmp/b`.

Use sequential calls when working-directory choice matters. The synchronous
command route resolves its `working_directory` inside the command lock. Its
relative request paths resolve against the tracked directory; the separate
working-directory setter uses the service process's filesystem context. Absolute
paths avoid those differing relative-path rules.

Neither route has computer-style idempotency keys. Repeating a command can repeat
file writes, installations, or other effects. After a lost async admission
response, inspect the operation list and target state before submitting again;
command text alone is not a unique operation identifier.

## Files and directories

`POST /file/read` and `/file/write` use Python file APIs rather than interpolating paths or content into shell commands. Paths expand `~`; relative paths resolve against the tracked working directory. Reads preserve newline sequences. Writes encode the text before opening the destination, preventing invalid encoding from truncating the file. A successful write replaces file contents and does not implicitly create missing parent directories.

```json
{"path":"report.txt","content":"First line\n","encoding":"utf-8"}
```

Use `/file/exists` and `/file/is-directory` for metadata checks. Their `output` field is a string representation of the boolean. These APIs provide text-file access. Missing parent directories are not created,
and there are no dedicated delete/mkdir or binary-transfer routes. Use the command
API or a separate transport when those operations are needed. Requests default
to UTF-8; use an explicit supported `encoding` for other text files. Filesystem
operations run outside the shell command lock, so a file read/write can overlap
with commands or another client's directory change. Use absolute file paths when
concurrent work is possible.

`GET /command/working-directory` reads the tracked directory. `POST /command/working-directory?path=...` records an existing directory and marks the shell directory stale so the next command changes into it. Prefer absolute paths when using this endpoint. This state is shared by all clients.

## Route reference

| Method | Route | Purpose |
| --- | --- | --- |
| POST | `/command/execute` | Execute a terminal command synchronously. |
| POST | `/command/execute-async` | Start executing a terminal command asynchronously. |
| GET | `/command/working-directory` | Get current working directory. |
| POST | `/command/working-directory` | Set working directory. |
| POST | `/file/read` | Read content from a file. |
| POST | `/file/write` | Write content to a file. |
| POST | `/file/is-directory` | Check if a path is a directory. |
| POST | `/file/exists` | Check if a path exists. |
| GET | `/operation/{operation_id}` | Get status of an asynchronous operation. |
| GET | `/operation/` | Get all active operations. |
| DELETE | `/operation/{operation_id}` | Cancel an asynchronous operation. |
| POST | `/operation/output` | Get the latest output from the terminal. |
| POST | `/operation/state` | Get the current state of the terminal operator. |
| POST | `/operation/cleanup` | Remove completed operation records. |

The application also exposes `GET /`, `GET /health`, `GET /test`, and `GET /status`. The health endpoint does not execute a shell command. See the running `/openapi.json` for query parameters and response models.

## Shutdown and native process ownership

Application shutdown cancels the periodic record-cleanup task and requests
cancellation of tracked async operations. It does not explicitly call the shell's
close method or join every cancelled command task. The service destructor closes
the shell, and timeout/session-replacement paths close it explicitly. A logged
shutdown completion therefore does not prove that all native commands and their
descendants have exited. Verify those processes through their owning OS process
manager when shutdown completion matters.

## Effective configuration

The lifespan applies working directory and file encoding and schedules record cleanup. The service selects its shell in code. Parsed `shell`, `max_operations`, and `default_timeout` configuration fields do not control shell selection, enforce queue capacity, or override the request model's default timeout. Do not use them as operational controls. See [configuration](configuration.md) for settings consumed by the launchers and lifespan.

## Source map

`api/command_routes.py`, `api/file_routes.py`, and `api/operation_routes.py` translate HTTP requests. `core/lifespan.py` owns the singleton service and cleanup task. `services/terminal_service.py` implements shell execution and files; `models/schemas.py` defines request and response defaults.
