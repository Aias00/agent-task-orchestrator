import assert from 'node:assert/strict';
import test from 'node:test';
import { BoardRequestError, responsibleLabel } from '../src/data/board-data.ts';
import { phaseInfo } from '../src/model/board-model.ts';
import { executionNextStep, executionStatus } from '../src/model/execution-labels.ts';
import { chooseLocale, errorNotice, listLabel, timeLabel, translator } from '../src/i18n/locale.ts';
import { messages } from '../src/i18n/messages.ts';

const en = translator('en');
const zh = translator('zh-CN');

test('supported saved language wins and browser languages are checked in preference order', () => {
   assert.equal(chooseLocale('en', ['zh-Hans-CN']), 'en');
   assert.equal(chooseLocale('zh-CN', ['en-GB']), 'zh-CN');
   assert.equal(chooseLocale('invalid', ['ja-JP', 'zh-Hant-TW', 'en']), 'zh-CN');
   assert.equal(chooseLocale(null, ['en-AU', 'zh']), 'en');
   assert.equal(chooseLocale(null, ['de-DE']), 'en');
   assert.equal(chooseLocale(null, []), 'en');
});

test('both languages have copy and matching template arguments', () => {
   const placeholders = (text) => [...text.matchAll(/\{(\w+)\}/g)].map(([, name]) => name).sort();
   for (const [key, [english, chinese]] of Object.entries(messages)) {
      assert.ok(english.trim(), key);
      assert.ok(chinese.trim(), key);
      assert.deepEqual(placeholders(english), placeholders(chinese), key);
   }
});

test('labels and guidance translate while opaque identifiers and task content are preserved', () => {
   const title = '等待前置 {title} + / %';
   assert.equal(en('previewCard', { title }), 'Preview ' + title);
   assert.equal(zh('previewCard', { title }), '预览 ' + title);
   assert.equal(listLabel(['prepare', 'package'], 'en'), 'prepare, package');
   assert.equal(listLabel(['prepare', 'package'], 'zh-CN'), 'prepare、package');
   assert.equal(en(phaseInfo('waiting_dependency')[1]), 'Waiting for dependencies');
   assert.equal(zh(phaseInfo('waiting_dependency')[1]), '等待前置');
   assert.equal(responsibleLabel('execution_host', zh), '执行宿主');
   assert.equal(responsibleLabel('__proto__', en), '__proto__');
   assert.equal(executionStatus('completed', zh), '已完成');
   assert.equal(executionNextStep('Wait for frozen materials', zh), 'Wait for frozen materials');
   assert.equal(executionNextStep('Wait for the frozen upstream inputs', zh), '等待冻结的上游输入');
});

test('time, counts and stored errors use the selected UI language', () => {
   const timestamp = 1796184000;
   const date = new Date(timestamp * 1000);
   assert.equal(timeLabel(timestamp, 'en', en), date.toLocaleString('en'));
   assert.equal(timeLabel(date.toISOString(), 'zh-CN', zh), date.toLocaleString('zh-CN'));
   assert.equal(timeLabel('invalid-date', 'zh-CN', zh), '未知');
   assert.equal(en('inboxOneQuestion', { count: 1 }), '1 action item');
   assert.equal(en('inboxQuestionCount', { count: 0 }), '0 action items');
   assert.equal(zh('inboxQuestionCount', { count: 0 }), '0 项待办');

   const error = new BoardRequestError(409, 'BINDING_CHANGED', 'Opaque server message');
   const message = errorNotice(error, 'boardLoadFailed');
   assert.equal(message.key, 'requestConflict');
   assert.match(en(message.key), /conflicted/);
   assert.match(zh(message.key), /冲突/);
   const uncertain = errorNotice(new BoardRequestError(409, 'REQUEST_UNRESOLVED'), 'boardLoadFailed');
   assert.equal(uncertain.key, 'requestUncertain');
   assert.match(en(uncertain.key), /unconfirmed/);
   assert.match(zh(uncertain.key), /尚未确认/);
   assert.equal(error.serverMessage, 'Opaque server message');
   assert.equal(error.code, 'BINDING_CHANGED');
});
