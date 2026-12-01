import { buildElement, setText } from '../utils/dom.js';
import { icon } from '../utils/icons.js';

let nextId = 0;

/**
 * Janela modal sobre a tela, com o <dialog> nativo: showModal prende o foco dentro dela e Esc fecha.
 * Clicar fora do cartão também fecha.
 * props: { title, body (elemento), footer (elemento opcional), onClose() }
 * O dono chama open() depois de montar e destroy() quando não precisar mais.
 */
export function createModal(props) {
  const titleId = `modal-title-${++nextId}`;
  const title = buildElement('h2', { class: 'modal__title', id: titleId });
  const closeButton = buildElement(
    'button',
    { class: 'button button--icon', type: 'button', 'aria-label': 'Fechar', title: 'Fechar (Esc)', on: { click: close } },
    icon('close'),
  );
  const card = buildElement(
    'div',
    { class: 'modal__card' },
    buildElement('header', { class: 'modal__header' }, title, closeButton),
    buildElement('div', { class: 'modal__body' }, props.body),
    props.footer ? buildElement('footer', { class: 'modal__footer' }, props.footer) : null,
  );
  const element = buildElement('dialog', { class: 'modal', 'aria-labelledby': titleId }, card);
  let closed = false;

  // Esc dispara "cancel": o fechamento passa pelo dono, que decide desmontar.
  element.addEventListener('cancel', (event) => {
    event.preventDefault();
    close();
  });
  element.addEventListener('mousedown', (event) => {
    if (event.target === element) close();
  });

  function close() {
    if (closed) return;
    closed = true;
    props.onClose?.();
  }

  function update(next) {
    props = { ...props, ...next };
    setText(title, props.title);
  }

  update(props);
  return {
    element,
    update,
    open() {
      document.body.append(element);
      element.showModal();
    },
    destroy() {
      if (element.open) element.close();
      element.remove();
    },
  };
}
