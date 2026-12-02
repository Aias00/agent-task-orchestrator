// Synthetic stdio peer for the Codex 0.171 app-server protocol.
const assert = require('node:assert/strict');
const readline = require('node:readline');
const mode = process.env.ATO_FIXTURE_NATIVE_MODE;
const threadId = 'fixture-thread',
  turnId = 'fixture-turn';
const send = (value) => console.log(JSON.stringify(value));
const event = (method, fields) => send({ method, params: { threadId, ...fields } });

function terminal(status = 'completed') {
  if (status === 'completed') {
    const text = JSON.stringify({ status, summary: 'fixture completed', blocker: '', next_step: '' });
    event('item/completed', {
      turnId,
      completedAtMs: 1,
      item: { id: 'msg', type: 'agentMessage', phase: 'final_answer', text },
    });
  }
  event('turn/completed', { turn: { id: turnId, status, items: [] } });
}

async function serve() {
  for await (const line of readline.createInterface({ input: process.stdin })) {
    const { id, method, params } = JSON.parse(line);
    const reply = (result) => send({ id, result });
    const reject = () => send({ id, error: { code: -32601, message: 'fixture' } });
    switch (method) {
      case 'initialize':
        assert.equal(params.clientInfo.name, 'ato');
        reply({
          codexHome: process.env.CODEX_HOME,
          platformFamily: 'unix',
          platformOs: 'fixture',
          userAgent: 'codex/0.171.0',
        });
        break;
      case 'initialized':
        break;
      case 'thread/start':
        assert.equal(params.sandbox, 'workspace-write');
        assert.equal(params.approvalPolicy, 'never');
        reply({
          thread: { id: threadId },
          cwd: params.cwd,
          approvalPolicy: 'never',
          sandbox: {
            type: mode === 'unsafe' ? 'dangerFullAccess' : 'workspaceWrite',
            networkAccess: false,
            writableRoots: [],
          },
        });
        break;
      case 'turn/start':
        assert.equal(params.threadId, threadId);
        assert.equal(params.outputSchema.type, 'object');
        assert.equal(params.sandboxPolicy.type, 'workspaceWrite');
        if (mode === 'unsupported') {
          reject();
          break;
        }
        reply({ turn: { id: turnId, status: 'inProgress', items: [] } });
        if (mode === 'disconnect') return;
        if (mode === 'late') terminal();
        if (mode === 'steer') {
          const usage = {
            totalTokens: 6,
            inputTokens: 4,
            outputTokens: 2,
            cachedInputTokens: 1,
            reasoningOutputTokens: 0,
          };
          for (let i = 0; i < 2; i++)
            event('thread/tokenUsage/updated', { turnId, tokenUsage: { total: usage, last: usage } });
        }
        break;
      case 'turn/steer':
        assert.equal(params.threadId, threadId);
        assert.equal(params.expectedTurnId, turnId);
        assert.ok(params.clientUserMessageId.startsWith('input-'));
        if (mode === 'steer') reply({ turnId });
        else if (mode === 'reject') reject();
        else assert.equal(mode, 'ack_unknown');
        terminal();
        break;
      case 'turn/interrupt':
        assert.deepEqual(params, { threadId, turnId });
        reply({});
        if (mode !== 'interrupt_unknown') terminal('interrupted');
        break;
      default:
        throw Error('Unknown method ' + method);
    }
  }
}
serve()
  .then(() => process.exit(0))
  .catch((error) => {
    console.error(error);
    process.exit(1);
  });
