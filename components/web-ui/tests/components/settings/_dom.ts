// Install happy-dom globals BEFORE react-dom is imported. react-dom decides
// at module load whether the DOM supports `input` events; if it is loaded
// without a window, controlled inputs never see fireEvent.change.
import { Window } from 'happy-dom';

const window = new Window({ url: 'https://localhost' });
// eslint-disable-next-line @typescript-eslint/no-explicit-any
(global as any).window = window;
// eslint-disable-next-line @typescript-eslint/no-explicit-any
(global as any).document = window.document;
// eslint-disable-next-line @typescript-eslint/no-explicit-any
(global as any).navigator = window.navigator;
// Radix primitives (Select) reach for a few DOM globals directly.
for (const key of ['DocumentFragment', 'HTMLElement', 'Element', 'Node', 'getComputedStyle', 'requestAnimationFrame', 'cancelAnimationFrame', 'MutationObserver', 'ResizeObserver'] as const) {
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const value = (window as any)[key];
  if (value !== undefined && !(key in global)) {
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    (global as any)[key] = typeof value === 'function' && !/^[A-Z]/.test(key) ? value.bind(window) : value;
  }
}
