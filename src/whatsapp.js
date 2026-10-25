import {
  makeWASocket,
  useMultiFileAuthState,
  DisconnectReason,
  fetchLatestBaileysVersion,
  jidNormalizedUser,
} from '@whiskeysockets/baileys';
import pino from 'pino';
import { EventEmitter } from 'node:events';
import { routeEvent, responsePlan, logDecision } from './core.js';
import { createHttpBackend } from './backend.js';
import { log, logError } from './logger.js';
import qrcode from 'qrcode-terminal';

export function createWhatsAppGateway({
  onPayload,
  backendUrl,
  backendToken,
  onError = console.error,
  authDir = './.baileys_auth',
} = {}) {
  const handlePayload = onPayload ?? createHttpBackend({ url: backendUrl, token: backendToken });
  const seen = new Map();
  const senderWindows = new Map();
  const configuredRateLimit = Number(process.env.RATE_LIMIT);
  const RATE_LIMIT = Number.isFinite(configuredRateLimit) && configuredRateLimit >= 0 ? configuredRateLimit : 100;
  const RATE_WINDOW_MS = 60 * 60 * 1000;
  const MAX_SEEN = 10000;
  const TTL_MS = 24 * 60 * 60 * 1000;
  let pending = 0;
  let stopping = false;
  let botId = '';
  let botIds = [];
  let ready = false;
  let disconnectTimer;
  let sock = null;
  const configuredDisconnectExitMs = Number(process.env.DISCONNECT_EXIT_MS);
  const disconnectExitMs = configuredDisconnectExitMs > 0 ? configuredDisconnectExitMs : 60_000;

  const emitter = new EventEmitter();

  function scheduleDisconnectExit() {
    clearTimeout(disconnectTimer);
    disconnectTimer = setTimeout(() => {
      log('gateway_disconnect_restart_requested', { delay_ms: disconnectExitMs });
      process.exit(1);
    }, disconnectExitMs);
    disconnectTimer.unref?.();
  }

  async function connectSocket() {
    if (stopping) return;
    const { state, saveCreds } = await useMultiFileAuthState(authDir);
    const { version: waVersion } = await fetchLatestBaileysVersion().catch(() => ({ version: [2, 3000, 1015901307] }));

    sock = makeWASocket({
      version: waVersion,
      auth: state,
      logger: pino({ level: process.env.BAILEYS_LOG_LEVEL || 'silent' }),
      printQRInTerminal: false,
      generateHighQualityLinkPreview: false,
      syncFullHistory: false,
    });

    sock.ev.on('creds.update', saveCreds);

    sock.ev.on('connection.update', update => {
      const { connection, lastDisconnect, qr } = update;
      if (qr) {
        qrcode.generate(qr, { small: true });
        emitter.emit('qr', qr);
      }

      if (connection === 'open') {
        ready = true;
        clearTimeout(disconnectTimer);
        disconnectTimer = undefined;

        const userJid = sock.user?.id ? jidNormalizedUser(sock.user.id) : '';
        botId = userJid.replace(/@s\.whatsapp\.net$/, '@c.us');
        const lid = sock.user?.lid ? jidNormalizedUser(sock.user.lid).replace(/@lid$/, '@c.us') : '';
        const rawLid = sock.user?.lid ? jidNormalizedUser(sock.user.lid) : '';
        botIds = [...new Set([botId, userJid, lid, rawLid])].filter(Boolean);

        emitter.emit('ready');
        log('gateway_ready', { bot_id: botId, bot_lid: lid });
      }

      if (connection === 'close') {
        ready = false;
        const statusCode = lastDisconnect?.error?.output?.statusCode;
        const isLoggedOut = statusCode === DisconnectReason.loggedOut;

        emitter.emit('disconnected', lastDisconnect?.error);
        log('gateway_disconnected', { status_code: statusCode, is_logged_out: isLoggedOut });

        if (isLoggedOut) {
          log('gateway_auth_failure', { message: 'Logged out from WhatsApp' });
          emitter.emit('auth_failure', 'Logged out');
          scheduleDisconnectExit();
          return;
        }

        scheduleDisconnectExit();

        if (!stopping) {
          setTimeout(() => {
            if (!stopping) {
              connectSocket().catch(err => logError('gateway_reconnect_failed', err));
            }
          }, 3000);
        }
      }
    });

    sock.ev.on('messages.upsert', async ({ messages, type }) => {
      if (type !== 'notify' && type !== 'append') return;
      for (const message of messages) {
        if (message.key?.fromMe) continue;
        await processIncomingMessage(message);
      }
    });
  }

  async function processIncomingMessage(message) {
    if (stopping || pending >= 100) {
      const id = message.key?.id || message.id?._serialized;
      log('message_dropped_queue_full', { pending, message_id: id });
      return;
    }
    pending += 1;
    try {
      const event = await normalizeWhatsAppMessage(message, sock);
      if (!event) return;

      const now = Date.now();
      const sender = event.senderId || event.chatId;
      const window = senderWindows.get(sender) ?? { started: now, count: 0 };
      if (now - window.started >= RATE_WINDOW_MS) { window.started = now; window.count = 0; }
      window.count += 1;
      senderWindows.set(sender, window);
      if (RATE_LIMIT > 0 && window.count > RATE_LIMIT) {
        log('message_dropped_rate_limit', { sender_id: sender });
        return;
      }

      for (const [id, expires] of seen) {
        if (expires <= now) seen.delete(id);
        else break;
      }
      if (senderWindows.size > 1000) {
        for (const [senderId, win] of senderWindows) {
          if (now - win.started >= RATE_WINDOW_MS) senderWindows.delete(senderId);
        }
      }

      const ids = new Set(seen.keys());
      const decision = routeEvent(event, botIds.length ? botIds : botId, ids);
      if (decision.logs.includes('ignored_group_no_mention')) return;
      if (decision.action !== 'reject_duplicate' && decision.payload.message_id) {
        seen.set(decision.payload.message_id, now + TTL_MS);
        while (seen.size > MAX_SEEN) seen.delete(seen.keys().next().value);
      }
      decision.logs.forEach(eventName => logDecision(eventName, decision.payload));

      if (decision.action !== 'process') return;

      // Mark message as read only when bot processes it (DM or Group mention)
      if (sock && message.key) {
        await sock.readMessages([message.key]).catch(() => {});
      }

      // Start typing state
      await sendTypingState(sock, event.chatId);

      const { _redacted, is_unsafe_request, _has_other_mentions, ...backendPayload } = decision.payload;
      const result = await handlePayload?.(backendPayload);

      if (result == null) return;
      const plan = responsePlan(decision.payload, result);

      // Keep typing active during the 1-2s delay before sending response
      await sendTypingState(sock, event.chatId);
      await new Promise(resolve => setTimeout(resolve, plan.delayMs));

      const targetChatJid = event.chatId.replace(/@c\.us$/, '@s.whatsapp.net');
      const targetMentions = (plan.mentions || []).map(id => String(id).replace(/@c\.us$/, '@s.whatsapp.net'));

      try {
        if (typeof message.reply === 'function') {
          await message.reply(plan.send, undefined, { mentions: plan.mentions });
        } else if (sock) {
          await sock.sendMessage(targetChatJid, {
            text: plan.send,
            mentions: targetMentions,
          });
        }
        if (plan.mentions.length) logDecision('response_sender_mention_added', decision.payload);
      } catch (error) {
        if (plan.mentions.length) logDecision('response_sender_mention_failed', decision.payload);
        if (typeof message.reply === 'function') {
          await message.reply(plan.send);
        } else if (sock) {
          await sock.sendMessage(targetChatJid, { text: plan.send });
        }
      } finally {
        await stopTypingState(sock, event.chatId);
      }
    } catch (error) {
      const id = message.key?.id || message.id?._serialized;
      logError('message_processing_failed', error, { message_id: id });
      onError(error);
    } finally {
      pending -= 1;
    }
  }

  const stop = async () => {
    if (stopping) return;
    stopping = true;
    clearTimeout(disconnectTimer);
    log('gateway_shutdown_started', { pending });
    const shutdownStart = Date.now();
    while (pending > 0 && Date.now() - shutdownStart < 3000) {
      await new Promise(resolve => setTimeout(resolve, 100));
    }
    if (sock) {
      try {
        sock.ev.removeAllListeners('connection.update');
        sock.ev.removeAllListeners('creds.update');
        sock.ev.removeAllListeners('messages.upsert');
        sock.end(undefined);
      } catch {}
      sock = null;
    }
    log('gateway_shutdown_completed');
  };

  const client = {
    on: (event, handler) => { emitter.on(event, handler); return client; },
    off: (event, handler) => { emitter.off(event, handler); return client; },
    emit: (event, ...args) => emitter.emit(event, ...args),
    destroy: async () => { await stop(); },
    getSocket: () => sock,
  };

  return {
    client,
    start: async () => {
      log('gateway_starting');
      await connectSocket();
    },
    health: () => ({ ready, stopping, pending }),
    stop,
  };
}

const groupMetadataCache = new Map();

async function resolvePn(sock, chatId, jid) {
  if (!jid) return '';
  const jidStr = String(jid);
  if (!jidStr.endsWith('@lid')) return jidStr;

  if (sock?.user?.lid) {
    const botLidUser = String(sock.user.lid).replace(/:\d+@/, '@').split('@')[0];
    const targetLidUser = jidStr.replace(/:\d+@/, '@').split('@')[0];
    if (botLidUser && targetLidUser && botLidUser === targetLidUser) {
      return sock.user.id ? jidNormalizedUser(sock.user.id) : jidStr;
    }
  }

  try {
    const pn = await sock?.signalRepository?.lidMapping?.getPNForLID(jidStr);
    if (pn) return jidNormalizedUser(pn);
  } catch {}

  try {
    if (sock && chatId && chatId.endsWith('@g.us')) {
      let cached = groupMetadataCache.get(chatId);
      if (!cached || Date.now() - cached.time > 5 * 60 * 1000) {
        const meta = await sock.groupMetadata(chatId).catch(() => null);
        if (meta) {
          cached = { meta, time: Date.now() };
          groupMetadataCache.set(chatId, cached);
        }
      }
      const participants = cached?.meta?.participants;
      if (Array.isArray(participants)) {
        const cleanTarget = jidStr.replace(/:\d+@/, '@').split('@')[0];
        const found = participants.find(p => {
          const pLid = p.lid ? String(p.lid).replace(/:\d+@/, '@').split('@')[0] : '';
          return pLid && pLid === cleanTarget;
        });
        if (found?.id && !found.id.endsWith('@lid')) {
          return jidNormalizedUser(found.id);
        }
      }
    }
  } catch {}

  return jidStr;
}

export async function normalizeWhatsAppMessage(message, sock = null) {
  if (!message) return null;
  if (message.fromMe || message.key?.fromMe) return null;

  if (message.type && message.type !== 'chat' && !(message.hasMedia && message.body)) {
    return null;
  }

  const chatId = message.key?.remoteJid
    || message.chat?.id?._serialized
    || message.from
    || '';

  const isGroup = chatId.endsWith('@g.us')
    || Boolean(message.key?.participant)
    || Boolean(message.author)
    || Boolean(message.chat?.isGroup);

  let senderId = message.key?.participant
    || message.author
    || message.participant
    || message.from
    || chatId;

  if (senderId && senderId.endsWith('@lid') && sock) {
    senderId = await resolvePn(sock, chatId, senderId);
  }

  const messageId = message.key?.id
    || message.id?._serialized
    || message.id?.id
    || (typeof message.id === 'string' ? message.id : '');

  let text = '';
  let mentionedJid = [];
  let quoted = null;
  let hasMedia = false;

  if (message.message) {
    let msgObj = message.message;
    if (msgObj.ephemeralMessage?.message) msgObj = msgObj.ephemeralMessage.message;
    if (msgObj.viewOnceMessage?.message) msgObj = msgObj.viewOnceMessage.message;
    if (msgObj.viewOnceMessageV2?.message) msgObj = msgObj.viewOnceMessageV2.message;
    if (msgObj.documentWithCaptionMessage?.message) msgObj = msgObj.documentWithCaptionMessage.message;

    text = msgObj.conversation
      || msgObj.extendedTextMessage?.text
      || msgObj.imageMessage?.caption
      || msgObj.videoMessage?.caption
      || msgObj.documentMessage?.caption
      || '';

    const ctx = msgObj.extendedTextMessage?.contextInfo
      || msgObj.imageMessage?.contextInfo
      || msgObj.videoMessage?.contextInfo;

    if (ctx?.mentionedJid) {
      mentionedJid = ctx.mentionedJid;
      if (Array.isArray(mentionedJid) && sock) {
        mentionedJid = await Promise.all(
          mentionedJid.map(id => (id && id.endsWith('@lid') ? resolvePn(sock, chatId, id) : id))
        );
      }
    }

    if (ctx?.quotedMessage) {
      const qInner = ctx.quotedMessage.ephemeralMessage?.message || ctx.quotedMessage;
      const qText = qInner.conversation
        || qInner.extendedTextMessage?.text
        || qInner.imageMessage?.caption
        || qInner.videoMessage?.caption
        || '';
      quoted = {
        messageId: ctx.stanzaId || '',
        senderId: ctx.participant || '',
        text: qText,
      };
    }

    hasMedia = Boolean(msgObj.imageMessage || msgObj.videoMessage || msgObj.audioMessage || msgObj.documentMessage || msgObj.stickerMessage);
  } else {
    text = message.body ?? '';
    mentionedJid = message.mentionedIds || message._data?.mentionedJidList || [];
    if (message.hasQuotedMsg && typeof message.getQuotedMessage === 'function') {
      try {
        const q = await message.getQuotedMessage();
        if (q) {
          quoted = {
            messageId: q.id?._serialized || q.id?.id || (typeof q.id === 'string' ? q.id : ''),
            senderId: q.author ?? q.from ?? '',
            text: q.body ?? '',
          };
        }
      } catch {}
    } else if (message.quotedMessage) {
      quoted = message.quotedMessage;
    }
    hasMedia = Boolean(message.hasMedia);
  }

  if (hasMedia && !text) return null;

  return {
    _raw: message,
    chatType: isGroup ? 'group' : 'dm',
    chatId,
    senderId,
    messageId,
    text,
    mentionedJid,
    quotedMessage: quoted,
  };
}

async function sendTypingState(sock, chatId) {
  if (!sock || !chatId) return;
  const targetJid = chatId.replace(/@c\.us$/, '@s.whatsapp.net');
  try {
    await sock.sendPresenceUpdate('composing', targetJid);
  } catch {}
}

async function stopTypingState(sock, chatId) {
  if (!sock || !chatId) return;
  const targetJid = chatId.replace(/@c\.us$/, '@s.whatsapp.net');
  try {
    await sock.sendPresenceUpdate('paused', targetJid);
  } catch {}
}
