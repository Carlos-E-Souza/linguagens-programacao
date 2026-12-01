// Helpers de DOM. Regra do projeto: texto vindo do usuário ou do servidor entra sempre como nó de texto
// (buildElement() com strings ou setText), nunca por innerHTML.

/**
 * Cria um elemento. attrs aceita: class, dataset (objeto), on (objeto evento → função), qualquer atributo
 * (aria-*, type, ...) e propriedades booleanas (disabled, hidden). Valores null/false/undefined são ignorados.
 * Filhos podem ser elementos, strings (viram texto) ou arrays.
 */
export function buildElement(tag, attrs = {}, ...children) {
  const element = document.createElement(tag);
  for (const [key, value] of Object.entries(attrs)) {
    if (value === null || value === undefined || value === false) continue;
    if (key === 'class') element.className = value;
    else if (key === 'dataset') Object.assign(element.dataset, value);
    else if (key === 'on') for (const [event, handler] of Object.entries(value)) element.addEventListener(event, handler);
    else if (key in element && typeof value === 'boolean') element[key] = value;
    else element.setAttribute(key, value === true ? '' : String(value));
  }
  append(element, children);
  return element;
}

function append(element, children) {
  for (const child of children) {
    if (child === null || child === undefined || child === false) continue;
    if (Array.isArray(child)) append(element, child);
    else element.append(child instanceof Node ? child : document.createTextNode(String(child)));
  }
}

/** Troca o texto do elemento só se ele mudou (evita reflow e preserva seleção). */
export function setText(element, text) {
  const value = text ?? '';
  if (element.textContent !== value) element.textContent = value;
}

/** Liga ou desliga uma classe. */
export function toggleClass(element, name, enabled) {
  element.classList.toggle(name, Boolean(enabled));
}

/** Substitui todos os filhos do elemento. */
export function replaceChildren(element, ...children) {
  element.replaceChildren();
  append(element, children);
}

/**
 * Reordena os filhos de parent para ficarem exatamente como nodes, movendo apenas o que estiver fora do lugar.
 * Nós que não estão em nodes são removidos.
 */
export function reconcileChildren(parent, nodes) {
  const keep = new Set(nodes);
  for (const child of [...parent.children]) {
    if (!keep.has(child)) child.remove();
  }
  nodes.forEach((node, index) => {
    if (parent.children[index] !== node) parent.insertBefore(node, parent.children[index] ?? null);
  });
}
