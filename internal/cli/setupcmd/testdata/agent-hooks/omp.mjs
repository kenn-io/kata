import assert from 'node:assert/strict';
import {dirname} from 'node:path';
import {pathToFileURL} from 'node:url';
const [projectPath, userPath, cwd] = process.argv.slice(2);
const project = (await import(pathToFileURL(projectPath))).default;
const user = (await import(pathToFileURL(userPath))).default;
let contract = 'contract current', inWorkspace = true, failContract = false;
const calls = [], notifications = [], handlers = new Map();
function host(api) {
  return {
    ...api,
    on(name, fn) { const list = handlers.get(name) || []; list.push(fn); handlers.set(name, list); },
  };
}
const omp = host({zod: {}, async exec(exe, args, opts) {
  calls.push({exe, args, opts});
  // The adapter swallows errors thrown here, so call shapes are asserted
  // below from the recorded calls instead.
  if (args[3] === 'daemon') return {code: 1, stdout: '', stderr: 'daemon is not running', killed: false};
  if (args[0] === 'agent-contract-hook') {
    if (failContract && args.includes('--source')) return {code: 1, stdout: '', stderr: 'failed', killed: false};
    const text = args.includes('--source') ? contract : 'built-in contract';
    return {code: 0, stdout: JSON.stringify({hookSpecificOutput: {additionalContext: inWorkspace ? text : ''}}), stderr: '', killed: false};
  }
  if (args[0] === 'inbox') {
    assert.deepEqual(args, ['inbox', '--context', '--for', process.env.KATA_INBOX_USER]);
    return {code: 0, stdout: 'request A', stderr: '', killed: false};
  }
  return {code: 0, stdout: '', stderr: '', killed: false};

}});

// A Pi host shares PI_CODING_AGENT_DIR but has no zod; the adapter stays out.
project(host({async exec() { assert.fail('Pi host must not run Kata commands'); }}));
assert.equal(handlers.size, 0, 'the omp adapter registered on a Pi host');

const main = {cwd, agent: {kind: 'main'}, sessionManager: {getSessionId: () => 'omp-session'}, ui: {notify: (message, kind) => notifications.push({message, kind})}};
const sub = {...main, agent: {kind: 'sub'}};
async function emit(name, event, ctx = main) {
  const results = [];
  for (const fn of handlers.get(name) || []) results.push(await fn(event, ctx));
  return results.filter(result => result !== undefined);
}
const attentionModes = () => calls.filter(call => call.args[0] === 'agent-hook').map(call => call.args[3]);

// Loading both scopes, in either order, must select project exactly once.
project(omp);
user(omp);
await emit('session_start', {type: 'session_start'}, sub);
assert.deepEqual(attentionModes(), [], 'a subagent started attention');
await emit('session_start', {type: 'session_start'});
await emit('session_start', {type: 'session_start'});
assert.deepEqual(attentionModes(), ['start']);
const attention = mode => ['agent-hook', 'attention-native', 'omp', mode, '--session', 'omp-session', '--host-pid', String(process.pid), '--ref', 'issue-ref', '--workspace', cwd];
assert.deepEqual(calls.find(call => call.args[0] === 'agent-hook').args, attention('start'));

const base = ['base prompt'];
assert.deepEqual(await emit('before_agent_start', {type: 'before_agent_start', prompt: 'hi', systemPrompt: base}, sub), [], 'a subagent received Kata context');
const [result, ...extra] = await emit('before_agent_start', {type: 'before_agent_start', prompt: 'hi', systemPrompt: base});
assert.deepEqual(extra, [], 'more than one installation injected context');
assert.deepEqual(result.systemPrompt, ['base prompt', '<kata_contract>\ncontract current\n</kata_contract>', '<kata_inbox>\nrequest A\n</kata_inbox>']);
assert.deepEqual(base, ['base prompt'], 'the base prompt was mutated');
assert.deepEqual(calls.find(call => call.args[0] === 'agent-contract-hook').args, ['agent-contract-hook', '--source', "contract '$;`.txt", '--workspace', cwd]);
assert.equal(calls[0].exe, "/example path/kata '$;`");

// An intentionally empty custom contract still allows inbox context in a workspace.
contract = '';
const [inboxOnly] = await emit('before_agent_start', {type: 'before_agent_start', systemPrompt: base});
assert.deepEqual(inboxOnly.systemPrompt, ['base prompt', '<kata_inbox>\nrequest A\n</kata_inbox>']);

// Outside a Kata workspace even an enabled inbox must stay untouched.
inWorkspace = false;
const before = calls.length;
assert.deepEqual(await emit('before_agent_start', {type: 'before_agent_start', prompt: 'hi', systemPrompt: base}), []);
assert.ok(!calls.slice(before).some(call => call.args[0] === 'inbox'));
assert.deepEqual(notifications, []);

failContract = true;
const outside = {...main, cwd: dirname(cwd)};
const start = calls.length;
assert.deepEqual(await emit('before_agent_start', {type: 'before_agent_start', systemPrompt: base}, outside), []);
assert.deepEqual(calls.splice(start).map(({args, opts}) => [args, opts.cwd]), [
  [['agent-contract-hook', '--source', 'user.txt', '--workspace', outside.cwd], outside.cwd],
  [['agent-contract-hook'], outside.cwd],
]);
assert.deepEqual(notifications, []);

inWorkspace = true;
const [failed] = await emit('before_agent_start', {type: 'before_agent_start', prompt: 'hi', systemPrompt: base});
assert.match(failed.systemPrompt[1], /Kata contract context is unavailable/);
assert.equal(notifications.length, 1);

// A subagent's shutdown must not end the main session's attention.
await emit('session_shutdown', {type: 'session_shutdown'}, sub);
assert.deepEqual(attentionModes(), ['start'], 'a subagent shutdown ended attention');
await emit('session_shutdown', {type: 'session_shutdown'});
await emit('session_shutdown', {type: 'session_shutdown'});
assert.deepEqual(attentionModes(), ['start', 'end']);
for (const call of calls) {
  assert.equal(call.opts.cwd, cwd);
  assert.equal(call.opts.timeout, call.args[0] === 'agent-hook' && call.args[3] === 'end' ? 1800 : 10000);
}
assert.deepEqual(calls.filter(call => call.args[0] === 'agent-hook').map(call => call.args), [attention('start'), attention('end')]);
console.log('omp native fixture passed');
