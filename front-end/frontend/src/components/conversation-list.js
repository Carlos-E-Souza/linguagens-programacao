import { buildElement, reconcileChildren, setText, toggleClass } from '../utils/dom.js';
import { formatListTime } from '../utils/dates.js';
import { icon } from '../utils/icons.js';
import { conversationTitle, lastActivity, otherMember, senderName } from '../utils/conversations.js';
import { createAvatar } from './avatar.js';

/**
 * Lista de conversas da barra lateral. Mantém um item por conversa (chave = id) e só atualiza o que mudou.
 * props: { conversations, activeId, currentUser, loaded, onSelect(conversationId) }
 */
export function createConversationList(props) {
  const list = buildElement('ul', { class: 'conversation-list__items', 'aria-label': 'Conversas' });
  const empty = buildElement(
    'div',
    { class: 'empty-state conversation-list__empty' },
    buildElement('span', { class: 'empty-state__icon' }, icon('inbox')),
    buildElement('p', { class: 'empty-state__title' }, 'Nenhuma conversa ainda'),
    buildElement('p', { class: 'empty-state__text' }, 'Use o botão + para começar uma conversa ou o de grupo para reunir várias pessoas.'),
  );
  const element = buildElement('nav', { class: 'conversation-list' }, list, empty);
  const items = new Map();

  function createItem(conversationId) {
    const avatar = createAvatar({ id: conversationId });
    const title = buildElement('span', { class: 'conversation-list__title' });
    const time = buildElement('time', { class: 'conversation-list__time' });
    const preview = buildElement('span', { class: 'conversation-list__preview' });
    const badge = buildElement('span', { class: 'conversation-list__badge' });
    const button = buildElement(
      'button',
      { class: 'conversation-list__button', type: 'button', on: { click: () => props.onSelect(conversationId) } },
      avatar.element,
      buildElement(
        'span',
        { class: 'conversation-list__text' },
        buildElement('span', { class: 'conversation-list__row' }, title, time),
        buildElement('span', { class: 'conversation-list__row' }, preview, badge),
      ),
    );
    const listItem = buildElement('li', { class: 'conversation-list__item' }, button);
    return { listItem, button, avatar, title, time, preview, badge, unread: 0 };
  }

  function updateItem(item, conversation) {
    const { currentUser } = props;
    const name = conversationTitle(conversation, currentUser);
    const group = conversation.type === 'group';
    const other = group ? null : otherMember(conversation, currentUser);
    item.avatar.update({ id: group ? conversation.id : other?.user_id, name, group, online: other?.online });
    setText(item.title, name);

    const last = conversation.last_message;
    setText(item.time, formatListTime(lastActivity(conversation)));
    let text = 'Sem mensagens';
    if (last) {
      const isOwn = last.sender_id === currentUser?.id;
      const prefix = isOwn ? 'Você: ' : group ? `${senderName(conversation, last.sender_id, currentUser).split(' ')[0]}: ` : '';
      text = prefix + last.body;
    }
    setText(item.preview, text);

    const unread = conversation.unread_count ?? 0;
    item.badge.hidden = unread === 0;
    setText(item.badge, unread > 99 ? '99+' : String(unread));
    toggleClass(item.button, 'conversation-list__button--unread', unread > 0);
    if (unread > item.unread) {
      // Destaque para mensagem nova: reinicia a animação do contador.
      item.badge.classList.remove('conversation-list__badge--bump');
      void item.badge.offsetWidth;
      item.badge.classList.add('conversation-list__badge--bump');
    }
    item.unread = unread;

    const active = conversation.id === props.activeId;
    toggleClass(item.button, 'conversation-list__button--active', active);
    if (active) item.button.setAttribute('aria-current', 'true');
    else item.button.removeAttribute('aria-current');

    const status = other ? (other.online ? ', online' : ', offline') : '';
    const unreadLabel = unread > 0 ? `, ${unread} não ${unread === 1 ? 'lida' : 'lidas'}` : '';
    item.button.setAttribute('aria-label', `${name}${status}${unreadLabel}`);
  }

  function update(next) {
    props = { ...props, ...next };
    const seen = new Set();
    const nodes = props.conversations.map((conversation) => {
      seen.add(conversation.id);
      let item = items.get(conversation.id);
      if (!item) {
        item = createItem(conversation.id);
        items.set(conversation.id, item);
      }
      updateItem(item, conversation);
      return item.listItem;
    });
    for (const conversationId of items.keys()) if (!seen.has(conversationId)) items.delete(conversationId);
    reconcileChildren(list, nodes);
    empty.hidden = !props.loaded || nodes.length > 0;
  }

  update(props);
  return { element, update, destroy() {} };
}
