import { create } from '@bufbuild/protobuf';
import { TestBed, type ComponentFixture } from '@angular/core/testing';
import { Role, UserSchema } from '../../../gen/zenitdeck/api/v1/auth_pb';
import { SessionStore } from '../../core/auth/session-store';

/** Signs in a user with `role` in the session store of the current TestBed. */
export function signIn(role: Role): void {
  TestBed.inject(SessionStore).set(create(UserSchema, { id: 'u1', username: 'ada', role }));
}

/** Waits for pending work and renders. */
export async function settle(fixture: ComponentFixture<unknown>, rounds = 3): Promise<void> {
  for (let i = 0; i < rounds; i++) {
    await fixture.whenStable();
    await new Promise((r) => setTimeout(r, 0));
    fixture.detectChanges();
  }
}

/** Types into an input, textarea or select the way the browser reports it. */
export function type(el: HTMLElement, selector: string, value: string): void {
  const control = el.querySelector<HTMLInputElement | HTMLTextAreaElement | HTMLSelectElement>(
    selector,
  );
  if (!control) {
    throw new Error(`no control ${selector}`);
  }
  control.value = value;
  control.dispatchEvent(new Event('input', { bubbles: true }));
  control.dispatchEvent(new Event('change', { bubbles: true }));
  control.dispatchEvent(new Event('blur'));
}

/** Clicks the first button whose text (or aria-label) contains `label`. */
export function clickButton(el: HTMLElement, label: string): void {
  const button = [...el.querySelectorAll<HTMLButtonElement>('button')].find(
    (b) => b.textContent?.includes(label) || b.getAttribute('aria-label')?.includes(label),
  );
  if (!button) {
    throw new Error(`no button ${label}`);
  }
  button.click();
}

/** Texts of all buttons. */
export function buttonTexts(el: HTMLElement): string[] {
  return [...el.querySelectorAll('button')].map((b) => b.textContent?.trim() ?? '');
}
