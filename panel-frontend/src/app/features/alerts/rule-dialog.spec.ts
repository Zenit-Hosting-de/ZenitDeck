import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { create } from '@bufbuild/protobuf';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  AlertMetric,
  AlertService,
  AlertSeverity,
  type AlertRule,
} from '../../../gen/zenitdeck/api/v1/alerts_pb';
import { ServerSchema } from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { RuleDialog, toggled, type RuleDialogData } from './rule-dialog';
import { clickButton, settle, type } from './spec-helpers';
import { testDiscordChannel, testRule, testSmtpChannel } from './testing';

interface SetupOptions {
  data?: Partial<RuleDialogData>;
  error?: Error;
  returnUndefined?: boolean;
}

async function setup(dataOrOptions: Partial<RuleDialogData> = {}, opts: Omit<SetupOptions, 'data'> = {}) {
  const requests: { op: string; rule: AlertRule | undefined }[] = [];
  const ref = { close: vi.fn() };
  let nextError = opts.error;
  const transport = createRouterTransport((router) =>
    router.service(AlertService, {
      createRule: (req) => {
        requests.push({ op: 'create', rule: req.rule });
        if (nextError) {
          const err = nextError;
          nextError = undefined;
          throw err;
        }
        return {
          rule: opts.returnUndefined
            ? undefined
            : req.rule
              ? Object.assign(req.rule, { id: 'new' })
              : undefined,
        };
      },
      updateRule: (req) => {
        requests.push({ op: 'update', rule: req.rule });
        if (nextError) {
          const err = nextError;
          nextError = undefined;
          throw err;
        }
        return { rule: opts.returnUndefined ? undefined : req.rule };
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
          ...dataOrOptions,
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

    type(el, '#rule-type', 'agentEvent');
    await settle(fixture);
    expect(el.querySelector('#rule-event')).not.toBeNull();
    expect(el.querySelector('#rule-resolve')).not.toBeNull();
  });

  it('presets threshold only when switching threshold unit kind', async () => {
    const { el, fixture } = await setup();
    const threshold = () => el.querySelector<HTMLInputElement>('#rule-threshold')?.value;

    type(el, '#rule-threshold', '88');
    type(el, '#rule-type', 'disk');
    await settle(fixture);
    // Same unit kind (percent): keep the user value.
    expect(threshold()).toBe('88');

    type(el, '#rule-type', 'load');
    await settle(fixture);
    expect(threshold()).toBe('2');

    type(el, '#rule-type', 'netRx');
    await settle(fixture);
    expect(threshold()).toBe('100000000');

    // Non-metric type does not clobber lastKind; returning to rate keeps user value.
    type(el, '#rule-threshold', '5000');
    type(el, '#rule-type', 'offline');
    await settle(fixture);
    type(el, '#rule-type', 'netTx');
    await settle(fixture);
    expect(threshold()).toBe('5000');
  });

  it('creates a disk rule for chosen servers with channels', async () => {
    const { el, fixture, ref, requests, submit } = await setup();
    type(el, '#rule-name', 'Platte voll');
    type(el, '#rule-type', 'disk');
    await settle(fixture);
    type(el, '#rule-threshold', '92,5');
    type(el, '#rule-mount', 'var');
    await submit();
    expect(errors(el)).toContain(TEXTE.alarme.regelDialog.mountUngueltig);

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

  it('validates labels scope, unit patterns, agent events, and durations', async () => {
    const { el, fixture, requests, submit } = await setup();
    type(el, '#rule-name', 'Labels');
    type(el, '#rule-scope', 'labels');
    await settle(fixture);
    await submit();
    expect(errors(el)).toContain(TEXTE.alarme.regelDialog.labelsFehlen);

    type(el, '#rule-scope', 'all');
    type(el, '#rule-type', 'unitFailed');
    await settle(fixture);
    await submit();
    expect(errors(el)).toContain(TEXTE.alarme.regelDialog.unitFehlt);

    type(el, '#rule-units', 'nginx.service, $(reboot)');
    await submit();
    expect(errors(el).some((e) => e?.includes('„$(reboot)“'))).toBe(true);

    type(el, '#rule-type', 'agentEvent');
    await settle(fixture);
    type(el, '#rule-event', 'BadEvent');
    type(el, '#rule-resolve', 'abc');
    type(el, '#rule-repeat', '-5');
    await submit();
    expect(requests).toEqual([]);
    expect(errors(el)).toEqual(
      expect.arrayContaining([
        TEXTE.alarme.regelDialog.ereignisUngueltig,
        TEXTE.alarme.regelDialog.sekundenUngueltig(86400),
        TEXTE.alarme.regelDialog.sekundenUngueltig(604800),
      ]),
    );
  });

  it('creates an agentEvent rule and labels inactive channels / missing servers clearly', async () => {
    const { el, fixture, ref, requests, submit } = await setup({
      channels: [testSmtpChannel({ enabled: false })],
      servers: undefined,
    });
    expect(el.textContent).toContain(TEXTE.alarme.regelDialog.kanalInaktiv('Ops-Mail'));
    type(el, '#rule-scope', 'servers');
    await settle(fixture);
    expect(el.textContent).toContain(TEXTE.alarme.regelDialog.serverLaedt);

    type(el, '#rule-scope', 'all');
    type(el, '#rule-name', 'Metrics dropped');
    type(el, '#rule-type', 'agentEvent');
    await settle(fixture);
    type(el, '#rule-event', 'metrics_dropped');
    type(el, '#rule-resolve', '600');
    await submit();
    expect(requests[0]?.rule?.condition?.kind).toMatchObject({
      case: 'agentEvent',
      value: { kind: 'metrics_dropped', autoResolveSeconds: 600 },
    });
    expect(ref.close).toHaveBeenCalledTimes(1);
  });

  it('shows empty server/channel hints when none exist', async () => {
    const { el, fixture } = await setup({ channels: [], servers: [] });
    expect(el.textContent).toContain(TEXTE.alarme.regelDialog.kanaeleLeer);
    type(el, '#rule-scope', 'servers');
    await settle(fixture);
    expect(el.textContent).toContain(TEXTE.alarme.regelDialog.serverLeer);
  });

  it('shows mapped error alert on API failure and generic error when API returns undefined', async () => {
    const failing = await setup({}, { error: new ConnectError('bad rule', Code.InvalidArgument) });
    type(failing.el, '#rule-name', 'CPU');
    await failing.submit();
    expect(failing.ref.close).not.toHaveBeenCalled();
    expect(failing.el.querySelector('z-alert')?.textContent).toContain(TEXTE.alarme.fehler.ungueltig);
    expect(failing.el.querySelector('z-alert')?.textContent).toContain('bad rule');

    await failing.submit();
    expect(failing.ref.close).toHaveBeenCalledTimes(1);

    TestBed.resetTestingModule();
    const empty = await setup({}, { returnUndefined: true });
    type(empty.el, '#rule-name', 'CPU');
    await empty.submit();
    expect(empty.ref.close).not.toHaveBeenCalled();
    expect(empty.el.querySelector('z-alert')?.textContent).toContain(TEXTE.alarme.regelDialog.fehler);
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

describe('toggled', () => {
  it('adds and removes ids without duplicates while preserving order', () => {
    expect(toggled(['a', 'b'], 'c', true)).toEqual(['a', 'b', 'c']);
    expect(toggled(['a', 'b'], 'a', true)).toEqual(['b', 'a']);
    expect(toggled(['a', 'b'], 'a', false)).toEqual(['b']);
    expect(toggled(['a', 'b'], 'z', false)).toEqual(['a', 'b']);
  });
});

