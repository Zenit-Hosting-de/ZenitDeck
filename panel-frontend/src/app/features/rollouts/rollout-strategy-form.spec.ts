import { Component, inject, signal } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { apply, form, submit } from '@angular/forms/signals';
import {
  defaultStrategyModel,
  rolloutStrategySchema,
  toRolloutStrategy,
  type RolloutStrategyModel,
} from './rollout-strategy';
import { RolloutStrategyForm } from './rollout-strategy-form';
import { ROLLOUTS_SETTINGS } from './rollouts-settings';
import { TEXTE } from '../../i18n/texte';

const S = TEXTE.rollouts.strategie;

@Component({
  imports: [RolloutStrategyForm],
  template: `<app-rollout-strategy-form [field]="f.strategy" />`,
})
class Host {
  private readonly settings = inject(ROLLOUTS_SETTINGS).strategy;
  readonly model = signal<{ strategy: RolloutStrategyModel }>({
    strategy: defaultStrategyModel(this.settings.defaults),
  });
  readonly f = form(this.model, (p) => apply(p.strategy, rolloutStrategySchema(this.settings.limits)));
}

async function setup() {
  const fixture = TestBed.createComponent(Host);
  await fixture.whenStable();
  fixture.detectChanges();
  const el = fixture.nativeElement as HTMLElement;
  const type = async (suffix: string, value: string) => {
    const input = el.querySelector<HTMLInputElement>(`input[id$="-${suffix}"]`)!;
    input.value = value;
    input.dispatchEvent(new Event('input'));
    input.dispatchEvent(new Event('blur'));
    await fixture.whenStable();
    fixture.detectChanges();
  };
  return { fixture, el, type, host: fixture.componentInstance };
}

describe('RolloutStrategyForm', () => {
  it('renders the defaults and writes changes into the caller model', async () => {
    const { el, type, host } = await setup();
    expect(el.querySelector<HTMLInputElement>('input[id$="-batch"]')!.value).toBe('1');
    expect(el.textContent).toContain(S.gesundheit);
    await type('batch', '4');
    await type('units', 'nginx.service');
    expect(toRolloutStrategy(host.model().strategy)).toMatchObject({
      batchSize: 4,
      healthCheck: { unitsActive: ['nginx.service'] },
    });
  });

  it('shows the errors of touched fields', async () => {
    const { el, type, host, fixture } = await setup();
    await type('wait', 'abc');
    expect(el.textContent).toContain(S.ganzzahl);
    await type('cpu', '150');
    expect(el.textContent).toContain(S.prozent);
    let submitted = false;
    await submit(host.f, async () => {
      submitted = true;
    });
    fixture.detectChanges();
    expect(submitted).toBe(false);
  });
});
