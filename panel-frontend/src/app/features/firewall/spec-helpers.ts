import type { ComponentFixture } from '@angular/core/testing';

/** Lets resources, promises and change detection settle. */
export async function settle(fixture: ComponentFixture<unknown>, rounds = 4): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await fixture.whenStable();
    fixture.detectChanges();
  }
}

/** Visible text of a button without its icon ligature. */
export function label(el: Element): string {
  const copy = el.cloneNode(true) as HTMLElement;
  copy.querySelectorAll('z-icon').forEach((i) => i.remove());
  return copy.textContent?.replace(/\s+/g, ' ').trim() ?? '';
}

/** The first button whose text (without icon) equals `text`. */
export function buttonByText(root: HTMLElement, text: string): HTMLButtonElement {
  const button = [...root.querySelectorAll('button')].find((b) => label(b) === text);
  if (!button) {
    throw new Error(
      `no button "${text}" in ${[...root.querySelectorAll('button')].map(label).join(' | ')}`,
    );
  }
  return button;
}

/** Sets the value of an input, textarea or select and fires the events forms listen to. */
export function typeInto(
  el: HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement,
  value: string,
): void {
  el.value = value;
  el.dispatchEvent(new Event('input'));
  el.dispatchEvent(new Event('change'));
  el.dispatchEvent(new Event('blur'));
}

/** The element matching `selector` inside `root`; throws if there is none. */
export function find<T extends Element = HTMLElement>(root: ParentNode, selector: string): T {
  const el = root.querySelector<T>(selector);
  if (!el) {
    throw new Error(`no element ${selector}`);
  }
  return el;
}

/** The button with the given accessible name (aria-label). */
export function buttonByLabel(root: ParentNode, label: string): HTMLButtonElement {
  return find<HTMLButtonElement>(root, `button[aria-label="${label}"]`);
}
