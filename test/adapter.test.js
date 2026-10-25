import assert from 'node:assert/strict';
import test from 'node:test';
import { createWhatsAppGateway } from '../src/whatsapp.js';

test('adapter public factory accepts backend URL without starting WhatsApp', () => {
  const gateway = createWhatsAppGateway({ backendUrl: 'http://127.0.0.1:1', onPayload: async () => null });
  assert.equal(typeof gateway.start, 'function');
  assert.equal(typeof gateway.client.on, 'function');
  gateway.client.destroy();
});

test('normalizeWhatsAppMessage ignores self-messages (fromMe)', async () => {
  const { normalizeWhatsAppMessage } = await import('../src/whatsapp.js');
  const result = await normalizeWhatsAppMessage({
    fromMe: true,
    type: 'chat',
    body: 'hello from bot self',
  });
  assert.equal(result, null);
});

test('normalizeWhatsAppMessage resolves messageId fallback robustly', async () => {
  const { normalizeWhatsAppMessage } = await import('../src/whatsapp.js');
  const result = await normalizeWhatsAppMessage({
    fromMe: false,
    type: 'chat',
    from: '628123456789@c.us',
    body: 'test msg',
    id: { id: 'FALLBACK_MSG_ID' },
    getChat: async () => ({ id: { _serialized: '628123456789@c.us' }, isGroup: false }),
  });
  assert.ok(result);
  assert.equal(result.messageId, 'FALLBACK_MSG_ID');
});
test('normalizeWhatsAppMessage parses Baileys DM conversation message correctly', async () => {
  const { normalizeWhatsAppMessage } = await import('../src/whatsapp.js');
  const baileysMsg = {
    key: {
      remoteJid: '628123456789@s.whatsapp.net',
      fromMe: false,
      id: 'BAILEYS_MSG_1',
    },
    message: {
      conversation: 'halo bot',
    },
  };
  const result = await normalizeWhatsAppMessage(baileysMsg);
  assert.ok(result);
  assert.equal(result.chatType, 'dm');
  assert.equal(result.chatId, '628123456789@s.whatsapp.net');
  assert.equal(result.senderId, '628123456789@s.whatsapp.net');
  assert.equal(result.messageId, 'BAILEYS_MSG_1');
  assert.equal(result.text, 'halo bot');
});

test('normalizeWhatsAppMessage parses Baileys group message with mentions and quoted message', async () => {
  const { normalizeWhatsAppMessage } = await import('../src/whatsapp.js');
  const baileysMsg = {
    key: {
      remoteJid: '1203630248234@g.us',
      fromMe: false,
      id: 'BAILEYS_GRP_MSG_2',
      participant: '628999999999@s.whatsapp.net',
    },
    message: {
      extendedTextMessage: {
        text: 'tolong cek ini @628111111111',
        contextInfo: {
          mentionedJid: ['628111111111@s.whatsapp.net'],
          stanzaId: 'QUOTED_STZ_ID',
          participant: '628222222222@s.whatsapp.net',
          quotedMessage: {
            conversation: 'pesan sebelumnya',
          },
        },
      },
    },
  };
  const result = await normalizeWhatsAppMessage(baileysMsg);
  assert.ok(result);
  assert.equal(result.chatType, 'group');
  assert.equal(result.chatId, '1203630248234@g.us');
  assert.equal(result.senderId, '628999999999@s.whatsapp.net');
  assert.equal(result.messageId, 'BAILEYS_GRP_MSG_2');
  assert.equal(result.text, 'tolong cek ini @628111111111');
  assert.deepEqual(result.mentionedJid, ['628111111111@s.whatsapp.net']);
  assert.deepEqual(result.quotedMessage, {
    messageId: 'QUOTED_STZ_ID',
    senderId: '628222222222@s.whatsapp.net',
    text: 'pesan sebelumnya',
  });
});

test('normalizeWhatsAppMessage ignores Baileys self-message (key.fromMe = true)', async () => {
  const { normalizeWhatsAppMessage } = await import('../src/whatsapp.js');
  const baileysMsg = {
    key: {
      remoteJid: '628123456789@s.whatsapp.net',
      fromMe: true,
      id: 'BAILEYS_SELF',
    },
    message: {
      conversation: 'my own response',
    },
  };
  const result = await normalizeWhatsAppMessage(baileysMsg);
  assert.equal(result, null);
});

test('normalizeEvent never includes bot itself (LID or phone) in response_mentions', async () => {
  const { normalizeEvent } = await import('../src/normalizer.js');
  const botPhone = '628970042064@c.us';
  const botLid = '123456789012345@lid';
  const botIds = [botPhone, botLid];

  const event = {
    chatType: 'group',
    chatId: '1203630248234@g.us',
    senderId: '628111111111@s.whatsapp.net',
    messageId: 'MSG-LID-1',
    text: 'halo @123456789012345',
    mentionedJid: ['123456789012345@lid'],
  };

  const payload = normalizeEvent(event, botIds);
  assert.equal(payload.is_bot_mentioned, true);
  // Only the sender should be in response_mentions, NOT the bot!
  assert.deepEqual(payload.response_mentions, ['628111111111@c.us']);
});
