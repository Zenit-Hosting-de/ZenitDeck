import { TestBed } from '@angular/core/testing';
import type { ServerPickRow } from './members-model';
import { ServerPicker } from './server-picker';
import { find, settle, typeInto } from './spec-helpers';

const ROWS: readonly ServerPickRow[] = [
  {
    id: 'srv-1',
    name: 'cp-1',
    online: true,
    system: 'Ubuntu 24.04 amd64',
    resources: '4 CPU, 8 GiB',
    disabledReason: '',
    note: '',
  },
  {
    id: 'srv-2',
    name: 'w-1',
    online: false,
    system: '',
    resources: '',
    disabledReason: '',
    note: 'Agent nicht verbunden',
  },
  {
    id: 'srv-3',
    name: 'BAD_NAME',
    online: true,
    system: 'Debian 12 amd64',
    resources: '2 CPU, 4 GiB',
    disabledReason: 'Ungültiger Knotenname',
    note: '',
  },
];

describe('ServerPicker', () => {
  it('renders rows, disables invalid servers, and shows offline notes', async () => {
    const fixture = TestBed.createComponent(ServerPicker);
    fixture.componentRef.setInput('rows', ROWS);
    fixture.componentRef.setInput('members', []);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const trs = el.querySelectorAll('[data-testid="server-row"]');
    expect(trs.length).toBe(3);

    expect(find<HTMLInputElement>(trs[0], 'input[type="checkbox"]').disabled).toBe(false);
    expect(trs[1].textContent).toContain('Agent nicht verbunden');
    expect(find<HTMLInputElement>(trs[2], 'input[type="checkbox"]').disabled).toBe(true);
    expect(trs[2].textContent).toContain('Ungültiger Knotenname');
  });

  it('assigns control-plane then worker, marks init server, changes roles, and unselects', async () => {
    const fixture = TestBed.createComponent(ServerPicker);
    fixture.componentRef.setInput('rows', ROWS);
    fixture.componentRef.setInput('members', []);
    fixture.componentRef.setInput('markInit', true);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    const trs = el.querySelectorAll('[data-testid="server-row"]');

    find<HTMLInputElement>(trs[0], 'input[type="checkbox"]').click();
    find<HTMLInputElement>(trs[1], 'input[type="checkbox"]').click();
    await settle(fixture);

    expect(fixture.componentInstance.members()).toEqual([
      { serverId: 'srv-1', role: 'control-plane' },
      { serverId: 'srv-2', role: 'worker' },
    ]);
    expect(trs[0].textContent).toContain('Init-Server');
    expect(trs[1].textContent).not.toContain('Init-Server');

    typeInto(find<HTMLSelectElement>(trs[1], 'select'), 'control-plane');
    await settle(fixture);
    expect(fixture.componentInstance.members()[1].role).toBe('control-plane');

    find<HTMLInputElement>(trs[0], 'input[type="checkbox"]').click();
    await settle(fixture);
    expect(fixture.componentInstance.members()).toEqual([
      { serverId: 'srv-2', role: 'control-plane' },
    ]);
    expect(trs[1].textContent).toContain('Init-Server');
  });

  it('omits init badge when markInit is false and disables controls when disabled', async () => {
    const fixture = TestBed.createComponent(ServerPicker);
    fixture.componentRef.setInput('rows', ROWS);
    fixture.componentRef.setInput('members', [{ serverId: 'srv-1', role: 'control-plane' }]);
    fixture.componentRef.setInput('markInit', false);
    fixture.componentRef.setInput('disabled', true);
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).not.toContain('Init-Server');
    expect(find<HTMLInputElement>(el, 'input[type="checkbox"]').disabled).toBe(true);
    expect(find<HTMLSelectElement>(el, 'select').disabled).toBe(true);
  });
});
