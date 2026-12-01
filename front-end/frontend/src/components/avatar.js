import { buildElement, setText, toggleClass } from '../utils/dom.js';
import { avatarHue, initials } from '../utils/conversations.js';

/**
 * Avatar com iniciais e, opcionalmente, o ponto de presença.
 * props: { id, name, group, online (true/false/undefined = sem indicador), size: 'sm' | 'md' }
 */
export function createAvatar(props) {
  const presence = buildElement('span', { class: 'avatar__presence' });
  const label = buildElement('span', { 'aria-hidden': 'true' });
  const element = buildElement('span', { class: 'avatar' }, label, presence);

  function update(next) {
    props = { ...props, ...next };
    setText(label, initials(props.name));
    element.style.setProperty('--avatar-hue', avatarHue(props.id));
    toggleClass(element, 'avatar--sm', props.size === 'sm');
    toggleClass(element, 'avatar--group', props.group);
    presence.hidden = props.online !== true;
  }

  update(props);
  return { element, update, destroy() {} };
}
