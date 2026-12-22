"""Codex execution over noca-agent's authoritative task store."""
from __future__ import annotations

import asyncio
from dataclasses import dataclass, field
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import tempfile
import sys
from uuid import uuid4

from noca_agent.executor import ExecutionResult, StepOutput
from noca_agent.planner import Plan, PlanStep
from noca_agent.store import Store, StoreError, TERMINAL
from pydantic_ai import RunUsage

from app import audit
from app.audit import redact, configured_secrets
from app.codex_runner import CodexRunner
from app.config import config
from app.model_proxy import model_proxy
from app.task_channel import TaskChannel


@dataclass
class Runtime:
    task_id: str
    root: Path
    query: str | None = None
    mode: str = 'sequential'
    approve_tools: bool = False
    intent: dict | None = None
    usage: RunUsage = field(default_factory=RunUsage)

    def audit(self, payload):
        if payload.get('event') == 'model_response':
            response = payload.get('response', {})
            response = response.get('response', response)
            usage = response.get('usage') or {}
            self.usage.input_tokens += usage.get('input_tokens', 0)
            self.usage.output_tokens += usage.get('output_tokens', 0)
            self.usage.cache_read_tokens += (usage.get('input_tokens_details') or {}).get('cached_tokens', 0)
        payload = {'timestamp': datetime.now(timezone.utc).isoformat(),
                   **payload, 'run_id': self.run_id}
        self.store.record_audit(self.task_id, self.token, redact(payload, configured_secrets()))

    def controls(self):
        return [r for r in self.store.read_task(self.task_id)['requests']
                if r['status'] == 'pending' or (r['kind'] == 'input' and r['status'] == 'answered')]

    def save(self, **kwargs):
        kwargs.setdefault("account_requests", False)
        # Decisions derived from a snapshot must be recomputed after a race.
        if 'expected_revision' in kwargs:
            return self.store.save_progress(self.task_id, self.token, **kwargs)
        # Controls/model-request reservations can advance the revision. Re-read,
        # then let the shared store reject a concurrent change before committing.
        for _ in range(20):
            revision = self.store.read_task(self.task_id)['revision']
            try:
                return self.store.save_progress(self.task_id, self.token,
                    expected_revision=revision, **kwargs)
            except StoreError as error:
                if error.code != 'stale_revision':
                    raise
        raise StoreError('storage_busy', retryable=True)

    def handle(self, operation, payload):
        if operation == 'audit':
            self.audit(payload)
        elif operation == 'browser_session':
            return (self.store.read_task(self.task_id)['checkpoint'] or {}).get('browser_session_id')
        elif operation == 'set_browser_session':
            task = self.store.read_task(self.task_id)
            checkpoint = {**(task['checkpoint'] or {}), 'browser_session_id': payload['session_id']}
            self.save(status=task['status'], reason='browser_session', checkpoint=checkpoint)
        elif operation == 'control':
            pending = self.controls()
            return {'pause_requested': any(r['kind'] in ('pause', 'replan') for r in pending),
                    'stop_requested': any(r['kind'] == 'stop' for r in pending),
                    'pending_injections': sum(r['kind'] == 'replan' for r in pending)}
        elif operation == 'intent':
            self.intent = payload
            self.audit({'event': 'terminal_intent', 'source': 'wrapper', **payload})
        elif operation == 'feedback':
            return self.store.request_input(self.task_id, self.token, payload['request_id'], payload)
        elif operation == 'feedback_list':
            return [r for r in self.store.read_task(self.task_id)['requests'] if r['kind'] == 'input']
        elif operation == 'summary':
            self.audit({'event': 'progress_reported', 'source': 'wrapper', **payload})
        else:
            raise ValueError('Unsupported task operation')
        return {'recorded': True}

    def prompt(self):
        task = self.store.read_task(self.task_id)
        pending = [r for r in task['requests'] if r['status'] in ('pending', 'answered', 'consumed') or (r['kind'] == 'replan' and r['status'] == 'applied')]
        context = {k: task[k] for k in ('task_id', 'query', 'mode', 'status', 'plan', 'checkpoint', 'revision')}
        context['resumed'] = self.query is None
        context['requests'] = pending
        context['service_endpoints'] = {'computer': config.services.computer_use_url,
            'browser': config.services.browser_url, 'terminal': config.services.terminal_use_url}
        context['previous_step_results'] = [{'step_id': s['step_id'], 'status': s['status'], 'output': s['output']} for s in task['steps']]
        return [{'role': 'system', 'content': (
            'Execute the user task with Codex. Use the noca-runtime skill and noca-* wrappers for target services. '
            'Codex shell commands execute inside the sandbox. noca-terminal executes on the target machine. '
            f'Use {sys.executable} for local Python scripts. Run harness scripts with the local Codex shell, never through noca-terminal. '
            'Service TLS and authentication are configured. Check noca-task --json check-control between operations. '
            'Pause/stop requests require promptly ending this run; pending corrections take priority over the original query. '
            'Use noca-feedback ask for missing input and then exit. Use noca-progress report for milestones. '
            'Finish with noca-task terminate --status success|failure --message describing verified results. '
            'Never modify the harness, its configuration, database, or task environment variables. '
            'The database is authoritative; do not create task state files or nested harness runs. '
            'The plan uses the native Plan format; execute its requirements and prioritize subsequent corrections. '
            'You may delegate independent work to Codex agents and concurrent tool processes. '
            'Keep one coordinating agent responsible for feedback and terminal intent; workers report results to it. '
            'Wait for all workers before completion and serialize mutations to a shared browser or desktop. '
            'Reobserve targets before retrying interrupted external effects. Observe only the desktop or browser surfaces needed for the task.')},
            {'role': 'user', 'content': json.dumps(context, ensure_ascii=False)}]

    def step_result(self, state, message):
        return ExecutionResult(step_id='codex_main', profile='terminal_use',
            status=state, output=StepOutput(status='completed' if state == 'completed' else 'failed',
            conclusion=message or state) if state in ('completed', 'failed') else None,
            error=message if state == 'failed' else None, history=[], usage=self.usage,
            model_requests=self.usage.requests, observations=[])

    async def run(self):
        self.store = Store(self.root, create=self.query is not None)
        if self.query is None:
            task = self.store.read_task(self.task_id)
            if task['status'] in TERMINAL:
                raise StoreError('terminal_task')
            if task['missing_artifacts']:
                raise StoreError('missing_artifact')
            self.approve_tools = bool((task['checkpoint'] or {}).get('approve_tools', False))
            revision = task['revision']
        else:
            revision = None
        self.run_id = 'run_' + uuid4().hex
        with self.store.runner(self.task_id,
                new_task=(self.query, self.mode) if self.query is not None else None,
                resume_revision=revision, recover=self.query is None) as self.token:
            audit._sink = self.audit
            try:
                if self.store.read_task(self.task_id)['status'] == 'interrupted':
                    self.save(status='planning', reason='recovery_started')
                while True:
                    task = self.store.read_task(self.task_id)
                    pending = [r for r in task['requests'] if r['status'] == 'pending']
                    stops = [r['id'] for r in pending if r['kind'] == 'stop']
                    pauses = [r['id'] for r in pending if r['kind'] == 'pause']
                    replans = [r for r in pending if r['kind'] == 'replan']
                    if stops or (pauses and not replans):
                        try:
                            self.save(status='stopped' if stops else 'paused', reason='control',
                                      applied_requests=stops or pauses)
                        except StoreError as error:
                            if error.code == 'stop_pending':
                                continue
                            raise
                        break
                    if any(r['kind'] == 'input' for r in pending) and not replans:
                        try:
                            self.save(status='awaiting_input', reason='pending_input',
                                      expected_revision=task['revision'])
                        except StoreError as error:
                            if error.code == 'stale_revision':
                                continue
                            raise
                        break
                    superseded = [r['id'] for r in task['requests'] if replans and
                        ((r['kind'] == 'input' and r['status'] in ('pending', 'answered', 'consumed')) or
                         (r['kind'] == 'pause' and r['status'] == 'pending'))]
                    answered = [r['id'] for r in task['requests'] if r['kind'] == 'input' and r['status'] == 'answered' and r['id'] not in superseded]
                    corrections = [r['payload']['message'] for r in task['requests']
                                   if r['kind'] == 'replan' and r['status'] in ('pending', 'applied')]
                    plan = Plan(steps=[PlanStep(id='codex_main', profile='terminal_use',
                                description=task['query'])], requirements=[task['query'], *corrections])
                    self.run_id = 'run_' + uuid4().hex
                    try:
                        self.save(status='running', reason='codex_started', plan=plan.model_dump(),
                            expected_revision=task['revision'],
                            applied_requests=[r['id'] for r in replans], consumed_responses=answered,
                            superseded_requests=superseded,
                            checkpoint={**(task['checkpoint'] or {}), 'runtime': 'codex', 'run_id': self.run_id, 'approve_tools': self.approve_tools})
                    except StoreError as error:
                        if error.code in ('stale_revision', 'unanswered_input', 'stop_pending'):
                            continue
                        raise
                    messages = self.prompt()
                    self.intent = None
                    workspace = config.resolved_workspace_root / self.task_id
                    logs = self.root / self.task_id / 'logs' / self.run_id
                    # Unix socket paths have a short OS limit; never derive them from long state paths.
                    with tempfile.TemporaryDirectory(prefix='codex-task-') as directory:
                        channel_path = Path(directory) / 'task.sock'
                        async with TaskChannel(channel_path, self.handle):
                            upstream = config.codex_provider_metadata['base_url']
                            def before_request():
                                self.store.reserve_model_request(self.task_id, self.token, None)
                                self.usage.requests += 1
                            async with model_proxy(upstream, before_request, self.audit, config.default_model_settings) as url:
                                runner = CodexRunner(workspace, provider_base_url=url, env_overrides={
                                    'NOCA_RUNS_DIR': str(self.root), 'NOCA_TASK_ID': self.task_id,
                                    'NOCA_TASK_SOCKET': str(channel_path)})
                                process = await runner.start(messages, logs/'codex.stdout.log', logs/'codex.stderr.log')
                                wait = asyncio.create_task(runner.wait(process))
                                try:
                                    control_since = None
                                    while not wait.done():
                                        await asyncio.sleep(.2)
                                        if self.controls():
                                            control_since = control_since or asyncio.get_running_loop().time()
                                            # Cooperative preflight first; terminate a stuck model after a grace
                                            # period. Interrupted external effects must be reobserved on resume.
                                            if asyncio.get_running_loop().time() - control_since > config.codex.graceful_shutdown_seconds:
                                                if process.returncode is None:
                                                    runner.stop(process)
                                                break
                                    try:
                                        exit_code = await asyncio.wait_for(asyncio.shield(wait), 10)
                                    except asyncio.TimeoutError:
                                        runner.stop(process, force=True)
                                        exit_code = await wait
                                finally:
                                    if not wait.done():
                                        runner.stop(process, force=True)
                                        await asyncio.gather(wait, return_exceptions=True)
                    task = self.store.read_task(self.task_id)
                    pending = [r for r in task['requests'] if r['status'] == 'pending']
                    if any(r['kind'] in ('pause', 'stop') for r in pending):
                        continue
                    if any(r['kind'] == 'replan' for r in pending):
                        self.run_id = 'run_' + uuid4().hex
                        continue
                    if any(r['kind'] == 'input' for r in pending):
                        try:
                            self.save(status='awaiting_input', reason='human_input',
                                      expected_revision=task['revision'],
                                      results=[self.step_result('awaiting_input', '')])
                        except StoreError as error:
                            if error.code == 'stale_revision':
                                continue
                            raise
                        break
                    # A reply can arrive before the asking process exits. Deliver
                    # it in another execution instead of failing or losing it.
                    if any(r['kind'] == 'input' and r['status'] == 'answered' for r in task['requests']):
                        continue
                    intent = self.intent or {}
                    success = exit_code == 0 and intent.get('status') == 'success'
                    message = intent.get('message') or f'Codex exited with status {exit_code} without a successful terminal result'
                    try:
                        self.save(status='succeeded' if success else 'failed', reason='codex_finished',
                            expected_revision=task['revision'],
                            final={'status': 'succeeded' if success else 'failed', 'conclusion': message, 'runtime': 'codex'},
                            results=[self.step_result('completed' if success else 'failed', message)],
                            account_requests=False, require_no_controls=True)
                    except StoreError as error:
                        if error.code in ('stale_revision', 'control_pending', 'pending_requests'):
                            continue
                        raise
                    break
            finally:
                audit._sink = None
        return self.store.read_task(self.task_id)


def control_task(root, task_id, kind):
    store = Store(root)
    request = store.queue_control(task_id, kind+'-'+uuid4().hex, kind)
    if request['status'] == 'applied':
        return request
    try:
        with store.runner(task_id, control=True, recover=True) as token:
            task = store.read_task(task_id)
            if task['status'] == 'interrupted' and kind == 'pause':
                return request
            pending = [r['id'] for r in task['requests'] if r['kind'] == kind and r['status'] == 'pending']
            if pending:
                store.save_progress(task_id, token, expected_revision=task['revision'],
                    status='stopped' if kind == 'stop' else 'paused', reason='control', applied_requests=pending)
    except StoreError as error:
        if error.code != 'runner_active':
            raise
    return request
