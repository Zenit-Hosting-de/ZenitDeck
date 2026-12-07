import { TestBed } from '@angular/core/testing';
import { ConfirmFields, confirmErrors, confirmValid } from './confirm-fields';

const pattern = /^[0-9]{6,8}$/;

describe('confirm fields', () => {
  it.each([
    {
      name: '',
      code: '',
      nameErr: 'Gib den Clusternamen ein.',
      codeErr: 'Gib den Einmalcode ein.',
    },
    {
      name: 'other',
      code: '12',
      nameErr: 'Der Name stimmt nicht mit dem Clusternamen überein.',
      codeErr: 'Der Einmalcode besteht aus 6 bis 8 Ziffern.',
    },
    { name: ' prod ', code: '123456', nameErr: '', codeErr: '' },
    {
      name: 'prod',
      code: '111111',
      nameErr: '',
      codeErr: expect.stringContaining('falsch'),
      rejected: '111111',
    },
  ])('confirmErrors($name, $code)', ({ name, code, nameErr, codeErr, rejected }) => {
    const e = confirmErrors(name, code, 'prod', pattern, rejected);
    expect(e).toEqual({ name: nameErr, code: codeErr });
  });

  it('is valid only without errors', () => {
    expect(confirmValid({ name: '', code: '' })).toBe(true);
    expect(confirmValid({ name: 'x', code: '' })).toBe(false);
  });

  it('shows errors once requested and writes the typed values', async () => {
    const fixture = TestBed.createComponent(ConfirmFields);
    fixture.componentRef.setInput('clusterName', 'prod');
    fixture.componentRef.setInput('errors', { name: 'Name fehlt', code: '' });
    await fixture.whenStable();
    const el = fixture.nativeElement as HTMLElement;
    expect(el.textContent).not.toContain('Name fehlt');
    fixture.componentRef.setInput('showErrors', true);
    await fixture.whenStable();
    expect(el.textContent).toContain('Name fehlt');
    const input = el.querySelector('input') as HTMLInputElement;
    input.value = 'prod';
    input.dispatchEvent(new Event('input'));
    expect(fixture.componentInstance.name()).toBe('prod');
  });
});
