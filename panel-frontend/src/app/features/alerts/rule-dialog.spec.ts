import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { createRouterTransport } from '@connectrpc/connect';
import {
  AlertMetric,
  AlertService,
  AlertSeverity,
  type AlertRule,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { ServerSchema } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { RuleDialog, type RuleDialogData } from './rule-dialog';
import { clickButton, settle, type } from './spec-helpers';
import { testDiscordChannel, testRule, testSmtpChannel } from './testing';

async function setup(data: Partial<RuleDialogData> = {}) {
  const requests: { op: string; rule: AlertRule | undefined }[] = [];
  const ref = { close: vi.fn() };
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      createRule: (req) => {
        requests.push({ op: 'create', rule: req.rule });
        return { rule: req.rule ? Object.assign(req.rule, { id: 'new' }) : undefined };
      },
      updateRule: (req) => {
        requests.push({ op: 'update', rule: req.rule });
        return { rule: req.rule };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      {
        provide: DIALOG_DATA,
        useValue: {
          channels: [testSmtpChannel(), testDiscordChannel()],
          servers: [create(ServerSchema, { id: 'srv-1', name: 'web-01' })],
          ...data,
        } satisfies RuleDialogData,
      },
    ],
  });
  const fixture = TestBed.createComponent(RuleDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    el.querySelector('form')?.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, ref, requests, submit };
}

const errors = (el: HTMLElement) =>
  [...el.querySelectorAll('.z-field__error')].map((e) => e.textContent?.trim());

describe('RuleDialog', () => {
  it('requires a name and does not save an invalid form', async () => {
    const { el, requests, submit } = await setup();
    type(el, '#rule-threshold', '120');
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toContain('Gib der Regel einen Namen.');
    expect(errors(el)).toContain('Gib eine Zahl von 0 bis 100 an.');
  });

  it('shows the fields of the chosen condition type', async () => {
    const { el, fixture } = await setup();
    expect(el.querySelector('#rule-threshold')).not.toBeNull();
    expect(el.querySelector('#rule-mount')).toBeNull();

    type(el, '#rule-type', 'disk');
    await settle(fixture);
    expect(el.querySelector('#rule-mount')).not.toBeNull();

    type(el, '#rule-type', 'offline');
    await settle(fixture);
    expect(el.querySelector('#rule-threshold')).toBeNull();
    expect(el.querySelector('#rule-for')).not.toBeNull();

    type(el, '#rule-type', 'unitFailed');
    await settle(fixture);
    expect(el.querySelector('#rule-units')).not.toBeNull();
    expect(el.querySelector('#rule-for')).toBeNull();
    expect(el.querySelector('#rule-resolve')).not.toBeNull();
  });

  it('creates a disk rule for chosen servers with channels', async () => {
    const { el, fixture, ref, requests, submit } = await setup();
    type(el, '#rule-name', 'Platte voll');
    type(el, '#rule-type', 'disk');
    await settle(fixture);
    type(el, '#rule-threshold', '92,5');
    type(el, '#rule-mount', '/var');
    type(el, '#rule-severity', 'critical');
    type(el, '#rule-scope', 'servers');
    await settle(fixture);

    // No server chosen yet: the scope is invalid.
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toContain('Wähle mindestens einen Server.');

    const boxes = [...el.querySelectorAll<HTMLInputElement>('z-checkbox input')];
    const box = (label: string) =>
      boxes.find((b) => b.closest('z-checkbox')?.textContent?.includes(label));
    box('web-01')?.click();
    box('Ops-Mail')?.click();
    await settle(fixture);
    await submit();

    expect(requests).toHaveLength(1);
    const rule = requests[0]?.rule;
    expect(requests[0]?.op).toBe('create');
    expect(rule?.name).toBe('Platte voll');
    expect(rule?.severity).toBe(AlertSeverity.CRITICAL);
    expect(rule?.channelIds).toEqual(['ch-mail']);
    expect(rule?.scope?.selector).toMatchObject({ case: 'serverIds', value: { ids: ['srv-1'] } });
    expect(rule?.condition?.kind).toMatchObject({
      case: 'metric',
      value: { metric: AlertMetric.DISK_USED_PERCENT, threshold: 92.5, mountpoint: '/var' },
    });
    expect(ref.close).toHaveBeenCalledWith(expect.objectContaining({ id: 'new' }));
  });

  it('rejects bad unit patterns', async () => {
    const { el, fixture, requests, submit } = await setup();
    type(el, '#rule-name', 'Units');
    type(el, '#rule-type', 'unitFailed');
    await settle(fixture);
    type(el, '#rule-units', 'nginx.service, $(reboot)');
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el).some((e) => e?.includes('„$(reboot)“'))).toBe(true);
  });

  it('edits an existing rule with update', async () => {
    const { el, requests, submit } = await setup({ rule: testRule() });
    expect(el.querySelector<HTMLInputElement>('#rule-name')?.value).toBe('CPU hoch');
    expect(el.textContent).toContain('Regel „CPU hoch“ bearbeiten');
    type(el, '#rule-threshold', '95');
    await submit();
    expect(requests[0]?.op).toBe('update');
    expect(requests[0]?.rule?.id).toBe('r-cpu');
    expect(requests[0]?.rule?.condition?.kind.value).toMatchObject({ threshold: 95 });
  });

  it('closes without result on cancel', async () => {
    const { el, ref } = await setup();
    clickButton(el, 'Abbrechen');
    expect(ref.close).toHaveBeenCalledWith();
  });
});
