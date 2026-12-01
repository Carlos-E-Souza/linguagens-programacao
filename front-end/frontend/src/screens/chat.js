import {
  addMembers,
  createGroup,
  leaveGroup,
  loadDraft,
  loadOlderMessages,
  logout,
  openConversation,
  removeMember,
  retryMessage,
  saveDraft,
  searchUsers,
  sendMessage,
  startDirectConversation,
} from '../actions.js';
import { activeConversation, messagesOf, store, totalUnread } from '../state.js';
import { createAvatar } from '../components/avatar.js';
import { createChatWindow } from '../components/chat-window.js';
import { createConnectionIndicator } from '../components/connection-indicator.js';
import { createConversationList } from '../components/conversation-list.js';
import { createGroupDetails } from '../components/group-details.js';
import { createGroupModal } from '../components/group-modal.js';
import { createNewConversationModal } from '../components/new-conversation-modal.js';
import { buildElement, setText } from '../utils/dom.js';
import { icon } from '../utils/icons.js';

/**
 * Layout principal: barra lateral (usuário + conversas) e área da conversa aberta.
 * Assina o store e repassa a cada componente só a fatia de estado que ele usa.
 */
export function createChatScreen() {
  const state = store.get();
  const userId = state.user.id;

  const currentUserAvatar = createAvatar({ id: state.user.id, name: state.user.display_name, size: 'sm' });
  const currentUserName = buildElement('span', { class: 'sidebar__name' });
  const currentUserUsername = buildElement('span', { class: 'sidebar__username' });
  const logoutButton = buildElement(
    'button',
    { class: 'button button--icon', type: 'button', 'aria-label': 'Sair', title: 'Sair', on: { click: handleLogout } },
    icon('logout'),
  );

  const list = createConversationList({
    conversations: state.conversations,
    activeId: state.activeConversationId,
    currentUser: state.user,
    loaded: state.conversationsLoaded,
    onSelect: (conversationId) => openConversation(conversationId),
  });

  const sidebar = buildElement(
    'aside',
    { class: 'sidebar' },
    buildElement(
      'header',
      { class: 'sidebar__header' },
      currentUserAvatar.element,
      buildElement('div', { class: 'sidebar__identity' }, currentUserName, currentUserUsername),
      logoutButton,
    ),
    buildElement(
      'div',
      { class: 'sidebar__heading-row' },
      buildElement('h2', { class: 'sidebar__heading' }, 'Conversas'),
      buildElement(
        'button',
        {
          class: 'button button--icon',
          type: 'button',
          'aria-label': 'Nova conversa',
          title: 'Nova conversa',
          on: { click: () => showModal('new-conversation') },
        },
        icon('plus'),
      ),
      buildElement(
        'button',
        {
          class: 'button button--icon',
          type: 'button',
          'aria-label': 'Novo grupo',
          title: 'Novo grupo',
          on: { click: () => showModal('group') },
        },
        icon('users'),
      ),
    ),
    list.element,
  );

  const indicator = createConnectionIndicator({ state: state.connection });
  const noSelection = buildElement(
    'div',
    { class: 'empty-state' },
    buildElement('span', { class: 'empty-state__icon' }, icon('chat')),
    buildElement('p', { class: 'empty-state__title' }, 'Selecione uma conversa'),
    buildElement('p', { class: 'empty-state__text' }, 'Escolha uma conversa na lista para ver as mensagens.'),
  );
  const pane = buildElement('div', { class: 'chat-screen__pane' }, noSelection);
  const main = buildElement('main', { class: 'chat-screen__main' }, indicator.element, pane);
  const element = buildElement('div', { class: 'chat-screen' }, sidebar, main);

  let chatWindow = null;
  // Janela modal aberta: { kind: 'new-conversation' | 'group' | 'details', view, conversationId }.
  let modal = null;

  async function handleLogout() {
    logoutButton.disabled = true;
    // O Go fecha o banco no logout; espera as gravações iniciadas pela interface.
    if (chatWindow) await chatWindow.flushDrafts().catch(() => {});
    try {
      await logout();
    } finally {
      logoutButton.disabled = false;
    }
  }

  function showModal(kind) {
    closeModal();
    const current = store.get();
    const onClose = closeModal;
    let view;
    if (kind === 'new-conversation') {
      view = createNewConversationModal({
        search: searchUsers,
        onStart: async (userId) => {
          await startDirectConversation(userId);
          closeModal();
        },
        onClose,
      });
    } else if (kind === 'group') {
      view = createGroupModal({
        search: searchUsers,
        onCreate: async (name, memberIds) => {
          await createGroup(name, memberIds);
          closeModal();
        },
        onClose,
      });
    } else {
      const conversation = activeConversation(current);
      if (!conversation || conversation.type !== 'group') return;
      const conversationId = conversation.id;
      view = createGroupDetails({
        conversation,
        currentUser: current.user,
        search: searchUsers,
        onAdd: (memberIds) => addMembers(conversationId, memberIds),
        onRemove: (userId) => removeMember(conversationId, userId),
        onLeave: async () => {
          await leaveGroup(conversationId);
          closeModal();
        },
        onClose,
      });
      modal = { kind, view, conversationId };
      view.open();
      return;
    }
    modal = { kind, view };
    view.open();
  }

  function closeModal() {
    if (!modal) return;
    const { view } = modal;
    modal = null;
    view.destroy();
  }

  function render(current, previous) {
    setText(currentUserName, current.user.display_name);
    setText(currentUserUsername, `@${current.user.username}`);

    if (!previous || current.connection !== previous.connection) indicator.update({ state: current.connection });

    const unread = totalUnread(current);
    document.title = unread > 0 ? `(${unread > 99 ? '99+' : unread}) Chat` : 'Chat';

    if (
      !previous ||
      current.conversations !== previous.conversations ||
      current.activeConversationId !== previous.activeConversationId ||
      current.conversationsLoaded !== previous.conversationsLoaded
    ) {
      list.update({
        conversations: current.conversations,
        activeId: current.activeConversationId,
        loaded: current.conversationsLoaded,
      });
    }

    const conversation = activeConversation(current);

    // Detalhes do grupo acompanham a conversa; se ela sumiu (o usuário saiu ou foi removido), a janela fecha.
    if (modal?.kind === 'details') {
      const shown = current.conversations.find((candidate) => candidate.id === modal.conversationId);
      if (!shown) closeModal();
      else if (!previous || shown !== previous.conversations.find((candidate) => candidate.id === modal.conversationId)) {
        modal.view.update({ conversation: shown });
      }
    }

    if (!conversation) {
      if (chatWindow) {
        chatWindow.destroy();
        chatWindow = null;
        pane.replaceChildren(noSelection);
      }
      return;
    }
    const conversationId = conversation.id;
    const windowProps = {
      conversation,
      currentUser: current.user,
      page: messagesOf(current, conversationId),
      onLoadOlder: () => loadOlderMessages(conversationId),
      onRetry: () => (messagesOf(store.get(), conversationId).loaded ? loadOlderMessages(conversationId) : reopen(conversationId)),
      onSend: (body) => sendMessage(conversationId, body),
      onLoadDraft: (draftConversationId) => loadDraft(userId, draftConversationId),
      onSaveDraft: (draftConversationId, body) => saveDraft(userId, draftConversationId, body),
      onRetryMessage: (clientId) => retryMessage(clientId),
      onShowDetails: () => showModal('details'),
    };
    if (!chatWindow) {
      chatWindow = createChatWindow(windowProps);
      pane.replaceChildren(chatWindow.element);
    } else if (
      !previous ||
      conversation !== activeConversation(previous) ||
      current.messages[conversationId] !== previous.messages[conversationId]
    ) {
      chatWindow.update(windowProps);
    }
  }

  // Tentar de novo a primeira página: fecha e reabre a conversa.
  function reopen(conversationId) {
    store.set({ activeConversationId: null });
    openConversation(conversationId);
  }

  const unsubscribe = store.subscribe(render);
  render(state, null);

  return {
    element,
    update() {},
    destroy() {
      unsubscribe();
      closeModal();
      chatWindow?.destroy();
      document.title = 'Chat';
    },
  };
}
