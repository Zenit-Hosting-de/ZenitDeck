import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import {
  LogicalClusterService,
  type UpdateMemberRolesRequest,
} from '../../../gen/zenitdeck/api/v1/clusters_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { TEXTE } from '../../i18n/texte';
import { CLUSTERS_SETTINGS, DEFAULT_CLUSTERS_SETTINGS } from './clusters-settings';
import { RolesDialog, type RolesDialogData } from './roles-dialog';
import { buttonByText, settle, typeInto } from './spec-helpers';
import { testMember } from './testing';

const R = TEXTE.cluster.rollenDialog;
const M = TEXTE.cluster.mitglieder;

async function setup(
  data: Partial<RolesDialogData> = {},
  handler?: (req: UpdateMemberRolesRequest) => { member?: ReturnType<typeof testMember> },
) {
  const requests: UpdateMemberRolesRequest[] = [];
  const transport = createRouterTransport((router) =>
    router.service(LogicalClusterService, {
      updateMemberRoles: (req) => {
        requests.push(req);
        if (handler) {
          return handler(req);
        }
        return { member: testMember({ serverId: req.serverId, roles: req.roles }) };
      },
    }),
  );
  const ref = { close: vi.fn() };
  TestBed.configureTestingModule({
    providers: [
      { provide: CONNECT_TRANSPORT, useValue: transport },
      { provide: DialogRef, useValue: ref },
      {
        provide: DIALOG_DATA,
        useValue: {
          clusterId: 'c1',
          serverId: 'srv-1',
          serverName: 'web-01',
          roles: ['web', 'proxy'],
          ...data,
        } satisfies RolesDialogData,
      },
      { provide: CLUSTERS_SETTINGS, useValue: DEFAULT_CLUSTERS_SETTINGS },
    ],
  });
  const fixture = TestBed.createComponent(RolesDialog);
  await settle(fixture);
  const el = fixture.nativeElement as HTMLElement;
  const submitForm = async () => {
    el.querySelector('form')!.dispatchEvent(new Event('submit', { cancelable: true }));
    await settle(fixture);
  };
  return { fixture, el, requests, ref, submitForm };
}

const errors = (el: HTMLElement) =>
  [...el.querySelectorAll('.z-field__error, [role="alert"]')].map((e) => e.textContent?.trim() ?? '');

describe('RolesDialog', () => {
  it('prefills roles, parses/deduplicates/sorts them, and closes with updated member', async () => {
    const { el, requests, ref, submitForm } = await setup();
    expect(el.textContent).toContain(R.titel('web-01'));
    const input = el.querySelector<HTMLInputElement>('#member-roles')!;
    expect(input.value).toBe('web, proxy');

    typeInto(input, 'web, db-primary  web, cache');
    await submitForm();

    expect(requests).toHaveLength(1);
    expect(requests[0]).toMatchObject({
      clusterId: 'c1',
      serverId: 'srv-1',
      roles: ['cache', 'db-primary', 'web'],
    });
    expect(ref.close).toHaveBeenCalledWith(
      expect.objectContaining({ serverId: 'srv-1', roles: ['cache', 'db-primary', 'web'] }),
    );
  });

  it('closes with true when the API returns no member object and allows clearing roles', async () => {
    const { el, requests, ref, submitForm } = await setup({ roles: ['web'] }, () => ({}));
    typeInto(el.querySelector<HTMLInputElement>('#member-roles')!, '   ');
    await submitForm();

    expect(requests[0].roles).toEqual([]);
    expect(ref.close).toHaveBeenCalledWith(true);
  });

  it.each([
    { name: 'invalid role characters', value: 'Web', expected: TEXTE.cluster.rolleUngueltig('Web') },
    {
      name: 'too many roles',
      value: Array.from({ length: DEFAULT_CLUSTERS_SETTINGS.limits.rolesPerMember + 1 }, (_, i) => `r${i}`).join(','),
      expected: TEXTE.cluster.zuVieleRollen(DEFAULT_CLUSTERS_SETTINGS.limits.rolesPerMember),
    },
  ])('rejects $name without sending request', async ({ value, expected }) => {
    const { el, requests, ref, submitForm } = await setup();
    typeInto(el.querySelector<HTMLInputElement>('#member-roles')!, value);
    await submitForm();
    expect(requests).toHaveLength(0);
    expect(ref.close).not.toHaveBeenCalled();
    expect(errors(el)).toContain(expected);
  });

  it('displays API error, keeps dialog open, clears error on retry, and cancels cleanly', async () => {
    let fail = true;
    const { el, ref, submitForm } = await setup({}, (req) => {
      if (fail) {
        throw new ConnectError('forbidden', Code.PermissionDenied);
      }
      return { member: testMember({ roles: req.roles }) };
    });

    await submitForm();
    expect(el.textContent).toContain(M.fehlerTitel);
    expect(ref.close).not.toHaveBeenCalled();

    fail = false;
    await submitForm();
    expect(el.textContent).not.toContain(M.fehlerTitel);
    expect(ref.close).toHaveBeenCalledTimes(1);

    buttonByText(el, R.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
