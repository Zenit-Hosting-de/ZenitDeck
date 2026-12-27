import { TestBed } from '@angular/core/testing';
import type { SchemaField } from './config-schema';
import { SchemaForm } from './schema-form';
import { find, settle, typeInto } from './spec-helpers';

function field(
  overrides: Partial<SchemaField> & Pick<SchemaField, 'path' | 'key' | 'kind' | 'label'>,
): SchemaField {
  return {
    hint: '',
    required: false,
    options: [],
    defaultValue: overrides.kind === 'boolean' ? false : '',
    optionalGroup: false,
    children: [],
    ...overrides,
  };
}

const FIELDS: readonly SchemaField[] = [
  field({
    path: 'cni',
    key: 'cni',
    kind: 'enum',
    label: 'CNI',
    options: [
      { value: 'flannel', label: 'flannel' },
      { value: 'none', label: 'none' },
    ],
  }),
  field({
    path: 'cluster_cidr',
    key: 'cluster_cidr',
    kind: 'string',
    label: 'Pod-Netz',
    required: true,
    maxLength: 64,
  }),
  field({
    path: 'retention',
    key: 'retention',
    kind: 'integer',
    label: 'Aufbewahrung',
  }),
  field({
    path: 'tls_sans',
    key: 'tls_sans',
    kind: 'list',
    label: 'TLS SANs',
  }),
  field({
    path: 'secrets_encryption',
    key: 'secrets_encryption',
    kind: 'boolean',
    label: 'Secrets verschlüsseln',
  }),
  field({
    path: 'etcd_snapshots',
    key: 'etcd_snapshots',
    kind: 'group',
    label: 'Snapshots',
    children: [
      field({
        path: 'etcd_snapshots.s3',
        key: 's3',
        kind: 'group',
        label: 'S3-Ziel',
        hint: 'Externes Backup',
        optionalGroup: true,
        children: [
          field({
            path: 'etcd_snapshots.s3.bucket',
            key: 'bucket',
            kind: 'string',
            label: 'Bucket',
            required: true,
          }),
        ],
      }),
    ],
  }),
];

describe('SchemaForm', () => {
  it('renders all field kinds, toggles optional groups, and updates values two-way', async () => {
    const fixture = TestBed.createComponent(SchemaForm);
    fixture.componentRef.setInput('fields', FIELDS);
    fixture.componentRef.setInput('values', {
      cni: 'flannel',
      cluster_cidr: '10.42.0.0/16',
      retention: '5',
      tls_sans: '',
      secrets_encryption: true,
      'etcd_snapshots.s3': false,
      'etcd_snapshots.s3.bucket': '',
    });
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    const select = find<HTMLSelectElement>(el, 'select');
    expect([...select.options].map((o) => o.value)).toEqual(['', 'flannel', 'none']);
    typeInto(select, 'none');

    const textInputs = [...el.querySelectorAll<HTMLInputElement>('input[type="text"], input:not([type])')];
    expect(textInputs[0].getAttribute('maxlength')).toBe('64');
    expect(textInputs[1].getAttribute('inputmode')).toBe('numeric');
    typeInto(textInputs[0], '10.50.0.0/16');
    typeInto(textInputs[1], '10');

    const textarea = find<HTMLTextAreaElement>(el, 'textarea');
    typeInto(textarea, 'api.example.com');

    const topBool = el.querySelectorAll<HTMLInputElement>('input[type="checkbox"]')[0];
    expect(topBool.checked).toBe(true);
    topBool.click();

    const s3Group = find(el, '[data-testid="group-etcd_snapshots.s3"]');
    expect(s3Group.querySelector('input[type="text"], input:not([type])')).toBeNull();
    find<HTMLInputElement>(s3Group, 'input[type="checkbox"]').click();
    await settle(fixture);
    const bucketInput = find<HTMLInputElement>(s3Group, 'input[type="text"], input:not([type])');
    typeInto(bucketInput, 'my-backups');
    await settle(fixture);

    expect(fixture.componentInstance.values()).toEqual({
      cni: 'none',
      cluster_cidr: '10.50.0.0/16',
      retention: '10',
      tls_sans: 'api.example.com',
      secrets_encryption: false,
      'etcd_snapshots.s3': true,
      'etcd_snapshots.s3.bucket': 'my-backups',
    });
  });

  it('shows errors after blur or when showErrors is true, and respects disabled', async () => {
    const fixture = TestBed.createComponent(SchemaForm);
    fixture.componentRef.setInput('fields', FIELDS.slice(0, 2));
    fixture.componentRef.setInput('values', { cni: '', cluster_cidr: '' });
    fixture.componentRef.setInput('errors', { cni: 'CNI fehlt', cluster_cidr: 'CIDR ungültig' });
    await settle(fixture);
    const el = fixture.nativeElement as HTMLElement;

    expect(el.textContent).not.toContain('CIDR ungültig');
    find<HTMLInputElement>(el, 'input').dispatchEvent(new Event('blur'));
    await settle(fixture);
    expect(el.textContent).toContain('CIDR ungültig');
    expect(el.textContent).not.toContain('CNI fehlt');

    fixture.componentRef.setInput('showErrors', true);
    fixture.componentRef.setInput('disabled', true);
    await settle(fixture);
    expect(el.textContent).toContain('CNI fehlt');
    expect(find<HTMLSelectElement>(el, 'select').getAttribute('aria-invalid')).toBe('true');
    expect(find<HTMLSelectElement>(el, 'select').disabled).toBe(true);
    expect(find<HTMLInputElement>(el, 'input').disabled).toBe(true);
  });
});
