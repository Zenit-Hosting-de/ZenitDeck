import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { TestBed } from '@angular/core/testing';
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect';
import { create } from '@bufbuild/protobuf';
import {
  ServerSchema,
  ServerService,
  ServerStatus,
  type Server,
} from '../../../gen/zenitdeck/api/v1/server_pb';
import { CONNECT_TRANSPORT } from '../../core/api/transport';
import { ServerPickDialog } from './server-pick-dialog';
import { buttonByText, find, settle, typeInto } from './spec-helpers';
import { TEXTE } from '../../i18n/texte';

const D = TEXTE.firewall.serverDialog;

function makeServer(id: string, name: string, status = ServerStatus.ONLINE): Server {
  return create(ServerSchema, { id, name, status });
}

async function setup(options: { servers?: Server[]; error?: ConnectError } = {}) {
  const ref = { close: vi.fn<(server?: Server) => void>() };
  const transport = createRouterTransport((router) =>
    router.service(ServerService, {
      listServers: () => {
        if (options.error) {
          throw options.error;
        }
        return { servers: options.servers ?? [] };
      },
    }),
  );
  TestBed.configureTestingModule({
    providers: [
      { provide: DialogRef, useValue: ref },
      { provide: DIALOG_DATA, useValue: { templateName: 'webserver' } },
      { provide: CONNECT_TRANSPORT, useValue: transport },
    ],
  });
  const fixture = TestBed.createComponent(ServerPickDialog);
  await settle(fixture, 6);
  const el = fixture.nativeElement as HTMLElement;
  const submit = async () => {
    find<HTMLFormElement>(el, 'form').dispatchEvent(new Event('submit'));
    await settle(fixture, 4);
  };
  return { fixture, el, ref, submit };
}

describe('ServerPickDialog', () => {
  it('renders the template title, sorts servers alphabetically and marks offline servers', async () => {
    const { el } = await setup({
      servers: [
        makeServer('s-2', 'web-02', ServerStatus.OFFLINE),
        makeServer('s-1', 'db-01', ServerStatus.ONLINE),
      ],
    });
    expect(el.textContent).toContain(D.titel('webserver'));
    const options = [...find<HTMLSelectElement>(el, '#fw-server').querySelectorAll('option')].map(
      (o) => ({ value: o.value, label: o.textContent?.trim() }),
    );
    expect(options).toEqual([
      { value: '', label: '–' },
      { value: 's-1', label: 'db-01' },
      { value: 's-2', label: `web-02 (${D.offline})` },
    ]);
  });

  it('shows empty state when no servers exist', async () => {
    const { el } = await setup({ servers: [] });
    expect(el.textContent).toContain(D.keineServer);
  });

  it('shows load error when listServers fails and does not close on submit', async () => {
    const { fixture, el, ref, submit } = await setup({
      error: new ConnectError('panel down', Code.Unavailable),
    });
    expect(el.textContent).toContain(TEXTE.fehler.nichtVerfuegbar);
    typeInto(find<HTMLSelectElement>(el, '#fw-server'), 's-1');
    await settle(fixture);
    await submit();
    expect(ref.close).not.toHaveBeenCalled();
  });

  it('requires choosing a server and closes with the selected Server', async () => {
    const s1 = makeServer('s-1', 'db-01');
    const s2 = makeServer('s-2', 'web-01');
    const { fixture, el, ref, submit } = await setup({ servers: [s1, s2] });

    await submit();
    expect(el.textContent).toContain(D.serverFehlt);
    expect(ref.close).not.toHaveBeenCalled();

    typeInto(find<HTMLSelectElement>(el, '#fw-server'), 's-2');
    await settle(fixture);
    await submit();
    expect(ref.close).toHaveBeenCalledWith(s2);
  });

  it('closes without a result on cancel', async () => {
    const { el, ref } = await setup({ servers: [makeServer('s-1', 'db-01')] });
    buttonByText(el, D.abbrechen).click();
    expect(ref.close).toHaveBeenCalledWith();
  });
});
