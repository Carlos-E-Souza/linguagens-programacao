// Implementação falsa da ponte, usada fora do Wails (npm run dev) ou com VITE_MOCK=true, para desenvolver a
// interface sem o servidor. Imita as respostas e os eventos da camada Go.
//
// Envio de mensagens: o ACK chega após ~600ms; se o outro membro estiver online, a mensagem vira entregue e depois
// lida, e na conversa com Bruno ele responde. Para testar outros casos, no console (devtools):
//   mockChat.disconnect() / mockChat.reconnect() — mensagens enviadas offline ficam pendentes até reconectar;
//   uma mensagem que começa com "/falha" é recusada pelo "servidor" (status failed);
//   mockChat.receive(11, 'Oi', 3) — mensagem recebida (conversa, texto, remetente);
//   mockChat.presence(3, true) — contato entra ou sai.

const MINUTE = 60 * 1000;
const now = Date.now();
const isoTimestampAgo = (millisecondsAgo) => new Date(now - millisecondsAgo).toISOString();
const delay = (milliseconds) => new Promise((resolve) => setTimeout(resolve, milliseconds));

const currentUser = { id: 1, username: 'ana', display_name: 'Ana Ribeiro' };
const people = {
  2: { username: 'bruno', display_name: 'Bruno Costa', online: true },
  3: { username: 'carla', display_name: 'Carla Mendes', online: false },
  4: { username: 'diego', display_name: 'Diego Lima', online: true },
  5: { username: 'elisa', display_name: 'Elisa Prado', online: true },
  6: { username: 'fabio', display_name: 'Fábio Nunes', online: false },
};
const member = (userId, role = 'member') => ({
  user_id: userId,
  role,
  last_delivered: 0,
  last_read: 0,
  ...(userId === currentUser.id ? { ...currentUser, online: true } : people[userId]),
});

const lines = [
  'Bom dia! Conseguiu ver o relatório?',
  'Vi sim, ficou ótimo. Só ajustaria o gráfico da página 3.',
  'Combinado, mexo nisso hoje à tarde.',
  'Reunião continua às 15h?',
  'Continua. Vou mandar o link daqui a pouco.',
  'Alguém revisou o PR do cache local?',
  'Revisei. Deixei dois comentários sobre a paginação por sequência, mas no geral está pronto para entrar.',
  'Perfeito 👍',
];

function makeHistory(conversationId, count, senders, spacingMinutes) {
  return Array.from({ length: count }, (_, index) => {
    const sequence = index + 1;
    return {
      id: conversationId * 1000 + sequence,
      conversation_id: conversationId,
      sequence,
      sender_id: senders[index % senders.length],
      client_id: `mock-${conversationId}-${sequence}`,
      body: lines[index % lines.length],
      created_at: isoTimestampAgo((count - index) * spacingMinutes * MINUTE),
      status: 'read',
    };
  });
}

const histories = {
  10: makeHistory(10, 120, [2, 1, 2, 1, 1], 37),
  11: makeHistory(11, 14, [3, 4, 1, 3], 300),
  12: makeHistory(12, 3, [4, 1], 3000),
};
histories[10].at(-1).status = 'delivered';

const conversations = [
  { id: 10, type: 'direct', name: '', created_by: 1, members: [member(1), member(2)], unread_count: 0 },
  { id: 11, type: 'group', name: 'Projeto de LP', created_by: 3, members: [member(1), member(3, 'admin'), member(4)], unread_count: 3 },
  { id: 12, type: 'direct', name: '', created_by: 4, members: [member(1), member(4)], unread_count: 0 },
].map((conversation) => ({
  ...conversation,
  created_at: isoTimestampAgo(30 * 24 * 60 * MINUTE),
  last_sequence: histories[conversation.id].length,
  last_message: histories[conversation.id].at(-1),
}));

const conversationById = (conversationId) => conversations.find((conversation) => conversation.id === conversationId);

let nextConversationId = 100;
function addConversation({ type, name, members }) {
  const conversation = {
    id: nextConversationId++,
    type,
    name,
    created_by: currentUser.id,
    created_at: new Date().toISOString(),
    last_sequence: 0,
    last_message: null,
    unread_count: 0,
    members,
  };
  conversations.push(conversation);
  histories[conversation.id] = [];
  return conversation;
}

export function createMockBridge() {
  const listeners = new Map();
  const drafts = new Map();
  let loggedIn = false;
  let state = 'disconnected';

  const emit = (event, ...data) => listeners.get(event)?.forEach((callback) => callback(...data));
  const setState = (next) => {
    state = next;
    emit('connection:state', next);
  };
  const connect = async () => {
    setState('connecting');
    await delay(900);
    if (!loggedIn) return;
    setState('connected');
    flushQueue();
  };

  // Fila de envio: mensagens aguardando ACK, na ordem.
  const queue = [];
  const flushQueue = () => {
    for (const message of queue.splice(0)) deliver(message);
  };
  const deliver = async (message) => {
    await delay(600);
    if (state !== 'connected') {
      queue.push(message);
      return;
    }
    const history = histories[message.conversation_id];
    if (message.body.startsWith('/falha')) {
      emit('message:updated', {
        conversation_id: message.conversation_id,
        client_id: message.client_id,
        status: 'failed',
        created_at: message.created_at,
        error: 'Você não participa mais desta conversa.',
      });
      return;
    }
    const sequence = history.length + 1;
    const acked = { ...message, id: message.conversation_id * 1000 + sequence, sequence, status: 'sent', created_at: new Date().toISOString() };
    history.push(acked);
    const conversation = conversationById(acked.conversation_id);
    conversation.last_sequence = sequence;
    conversation.last_message = acked;
    emit('message:updated', {
      conversation_id: acked.conversation_id,
      client_id: acked.client_id,
      id: acked.id,
      sequence,
      status: 'sent',
      created_at: acked.created_at,
    });
    simulateReceipts(conversation, sequence);
    if (conversation.id === 10) simulateReply(conversation);
  };

  // Entregue quando todos os outros membros estão online; lida pouco depois.
  const simulateReceipts = async (conversation, sequence) => {
    const others = conversation.members.filter((participant) => participant.user_id !== currentUser.id);
    if (!others.every((participant) => participant.online)) return;
    for (const [status, wait] of [['delivered', 700], ['read', 1500]]) {
      await delay(wait);
      for (const participant of others) {
        histories[conversation.id].forEach((storedMessage) => {
          if (storedMessage.sender_id === currentUser.id && storedMessage.sequence <= sequence) storedMessage.status = status;
        });
        emit('message:status', { conversation_id: conversation.id, user_id: participant.user_id, up_to_sequence: sequence, status });
      }
    }
  };

  let replying = false;
  const simulateReply = async (conversation) => {
    if (replying) return;
    replying = true;
    await delay(1800);
    await delay(2500);
    replying = false;
    receive(conversation.id, 'Recebido! Já te respondo com calma.', 2);
  };

  const receive = (conversationId, body, senderId) => {
    const conversation = conversationById(conversationId);
    if (!conversation || state !== 'connected') return;
    const history = histories[conversationId];
    const sequence = history.length + 1;
    const message = {
      id: conversationId * 1000 + sequence,
      conversation_id: conversationId,
      sequence,
      sender_id: senderId,
      client_id: crypto.randomUUID(),
      body,
      created_at: new Date().toISOString(),
      status: 'sent',
    };
    history.push(message);
    conversation.last_sequence = sequence;
    conversation.last_message = message;
    conversation.unread_count += 1;
    emit('message:new', structuredClone(message));
    emit('conversation:updated', structuredClone(conversation));
  };
  const sent = new Map();
  const enqueue = (message) => {
    sent.set(message.client_id, message);
    if (state === 'connected') deliver(message);
    else queue.push(message);
  };

  window.mockChat = {
    disconnect: () => setState('disconnected'),
    reconnect: () => connect(),
    receive: (conversationId, body = 'Mensagem de teste', senderId = 2) => receive(conversationId, body, senderId),
    presence: (userId, online) => {
      for (const conversation of conversations) for (const participant of conversation.members) if (participant.user_id === userId) participant.online = online;
      emit('presence', { user_id: userId, online });
    },
  };

  return {
    async Register(username, displayName) {
      await delay(400);
      if (username === 'ana') throw 'Esse nome de usuário já está em uso. Escolha outro.';
      return { id: 9, username, display_name: displayName };
    },
    async Login(username, password) {
      await delay(500);
      if (password !== 'senha1234') throw 'Usuário ou senha incorretos.';
      loggedIn = true;
      connect();
      return { ...currentUser, username };
    },
    async RestoreSession() {
      await delay(150);
      return null;
    },
    async Logout() {
      loggedIn = false;
      setState('disconnected');
    },
    async CurrentUser() {
      return loggedIn ? currentUser : null;
    },
    async ConnectionState() {
      return state;
    },
    async ListConversations() {
      await delay(200);
      return structuredClone(conversations);
    },
    async LoadMessages(conversationId, before) {
      await delay(before ? 600 : 250);
      const all = histories[conversationId] ?? [];
      const upper = before || Infinity;
      return structuredClone(all.filter((message) => message.sequence < upper).slice(-50));
    },
    async LoadDraft(_userId, conversationId) {
      return drafts.get(conversationId) ?? '';
    },
    async SaveDraft(_userId, conversationId, body) {
      if (body) drafts.set(conversationId, body);
      else drafts.delete(conversationId);
    },
    async SendMessage(conversationId, body) {
      const text = body.trim();
      if (!text) throw 'Escreva uma mensagem antes de enviar.';
      const message = {
        id: 0,
        conversation_id: conversationId,
        sequence: 0,
        sender_id: currentUser.id,
        client_id: crypto.randomUUID(),
        body: text,
        created_at: new Date().toISOString(),
        status: 'pending',
      };
      enqueue(message);
      return structuredClone(message);
    },
    async RetryMessage(clientId) {
      const message = sent.get(clientId);
      if (!message) throw 'Esta mensagem não existe mais.';
      // Na nova tentativa o "servidor" aceita, para dar para ver o fluxo completo.
      const retried = { ...message, body: message.body.replace(/^\/falha\s*/, '') || 'mensagem', status: 'pending' };
      enqueue(retried);
      return structuredClone(retried);
    },
    async MarkAsRead(conversationId, upToSequence) {
      const conversation = conversationById(conversationId);
      if (!conversation || conversation.unread_count === 0) return;
      const unread = histories[conversationId].filter((message) => message.sender_id !== currentUser.id && message.sequence > upToSequence).length;
      conversation.unread_count = unread;
      emit('conversation:updated', structuredClone(conversation));
    },
    async SearchUsers(term) {
      await delay(250);
      const query = term.trim().toLowerCase().replace(/^@/, '');
      if (!query) return [];
      return Object.entries(people)
        .filter(([, person]) => person.username.includes(query) || person.display_name.toLowerCase().includes(query))
        .map(([personId, person]) => ({ id: Number(personId), username: person.username, display_name: person.display_name, online: person.online }));
    },
    async CreateDirectConversation(userId) {
      await delay(300);
      if (!people[userId]) throw 'Esse usuário não existe mais.';
      const existing = conversations.find((conversation) => conversation.type === 'direct' && conversation.members.some((participant) => participant.user_id === userId));
      if (existing) return structuredClone(existing);
      return structuredClone(addConversation({ type: 'direct', name: '', members: [member(currentUser.id), member(userId)] }));
    },
    async CreateGroup(name, memberIds) {
      await delay(400);
      if (!name.trim()) throw 'Dê um nome ao grupo.';
      const members = [member(currentUser.id, 'admin'), ...memberIds.map((memberId) => member(memberId))];
      return structuredClone(addConversation({ type: 'group', name: name.trim(), members }));
    },
    async AddMembers(conversationId, memberIds) {
      await delay(300);
      const conversation = conversationById(conversationId);
      for (const memberId of memberIds) {
        if (!conversation.members.some((participant) => participant.user_id === memberId)) conversation.members.push(member(memberId));
      }
      emit('conversation:updated', structuredClone(conversation));
    },
    async RemoveMember(conversationId, userId) {
      await delay(300);
      const conversation = conversationById(conversationId);
      const admin = conversation.members.find((participant) => participant.user_id === currentUser.id)?.role === 'admin';
      if (userId !== currentUser.id && !admin) throw 'Só administradores podem remover outros membros.';
      conversation.members = conversation.members.filter((participant) => participant.user_id !== userId);
      if (userId === currentUser.id) {
        conversations.splice(conversations.indexOf(conversation), 1);
        emit('conversation:removed', { conversation_id: conversationId });
      } else {
        emit('conversation:updated', structuredClone(conversation));
      }
    },
    on(event, callback) {
      if (!listeners.has(event)) listeners.set(event, new Set());
      listeners.get(event).add(callback);
      return () => listeners.get(event).delete(callback);
    },
  };
}
