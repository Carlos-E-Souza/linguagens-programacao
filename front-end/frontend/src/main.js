// Ponto de entrada: carrega os estilos, inicia a aplicação e troca de tela conforme store.screen.

import './styles/tokens.css';
import './styles/base.css';
import './styles/login.css';
import './styles/chat.css';
import './styles/dialogs.css';

import { boot } from './actions.js';
import { store } from './state.js';
import { createChatScreen } from './screens/chat.js';
import { createLoginScreen } from './screens/login.js';
import { buildElement } from './utils/dom.js';

const root = document.querySelector('#app');
let screen = null;
let screenName = null;

function mount(name, state) {
  screen?.destroy();
  screenName = name;
  if (name === 'login') screen = createLoginScreen({ notice: state.notice });
  else if (name === 'chat') screen = createChatScreen();
  else screen = { element: buildElement('div', { class: 'splash', role: 'status' }, buildElement('span', { class: 'spinner' }), buildElement('span', { class: 'visually-hidden' }, 'Carregando')), update() {}, destroy() {} };
  root.replaceChildren(screen.element);
}

store.subscribe((state) => {
  if (state.screen !== screenName) mount(state.screen, state);
  else if (state.screen === 'login') screen.update({ notice: state.notice });
});

mount(store.get().screen, store.get());
boot();
