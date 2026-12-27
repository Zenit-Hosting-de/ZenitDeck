import {
  buildConfig,
  defaultValues,
  isInactive,
  isSafePattern,
  listItems,
  parseConfigSchema,
  validateValues,
  valuesFromConfig,
  type SchemaField,
} from './config-schema';
import { K3S_SCHEMA, RKE2_SCHEMA } from './test-schemas';

function find(fields: readonly SchemaField[], path: string): SchemaField | undefined {
  for (const f of fields) {
    if (f.path === path) {
      return f;
    }
    const inner = find(f.children, path);
    if (inner) {
      return inner;
    }
  }
  return undefined;
}

describe('config schema', () => {
  const k3s = parseConfigSchema(K3S_SCHEMA, ['version']);

  it('generates fields with German labels and skips excluded paths', () => {
    expect(find(k3s, 'version')).toBeUndefined();
    const cni = find(k3s, 'cni')!;
    expect(cni.kind).toBe('enum');
    expect(cni.label).toBe('Netzwerk-Plugin (CNI)');
    expect(cni.options.map((o) => o.label)).toEqual(['flannel', 'Keines']);
    expect(cni.defaultValue).toBe('flannel');
    expect(find(k3s, 'tls_sans')?.kind).toBe('list');
    expect(find(k3s, 'secrets_encryption')?.defaultValue).toBe(true);
    expect(find(k3s, 'etcd_snapshots.retention')?.maximum).toBe(1000);
  });

  it('marks the S3 target as optional group and the snapshot group as plain group', () => {
    expect(find(k3s, 'etcd_snapshots')?.optionalGroup).toBe(false);
    const s3 = find(k3s, 'etcd_snapshots.s3')!;
    expect(s3.optionalGroup).toBe(true);
    expect(s3.children.find((c) => c.key === 'bucket')?.required).toBe(true);
  });

  it('uses the distribution specific enum values (RKE2)', () => {
    const rke2 = parseConfigSchema(RKE2_SCHEMA, ['version']);
    expect(find(rke2, 'cni')?.options.map((o) => o.value)).toEqual([
      'canal',
      'calico',
      'cilium',
      'none',
    ]);
    expect(find(rke2, 'ingress')?.defaultValue).toBe('ingress-nginx');
  });

  it('rejects text without properties', () => {
    expect(() => parseConfigSchema('{"type":"object"}')).toThrow();
    expect(() => parseConfigSchema('no json')).toThrow();
  });

  it('ignores unsupported property types', () => {
    const fields = parseConfigSchema(
      '{"type":"object","properties":{"a":{"type":"number"},"b":{"type":"array","items":{"type":"object"}},"c":{"type":"string"}}}',
    );
    expect(fields.map((f) => f.key)).toEqual(['c']);
  });

  it('builds the defaults into a configuration without the switched-off S3 group', () => {
    const values = defaultValues(k3s);
    expect(values['etcd_snapshots.s3']).toBe(false);
    expect(buildConfig(k3s, values, { version: 'v1.31.4+k3s1' })).toEqual({
      cni: 'flannel',
      cluster_cidr: '10.42.0.0/16',
      service_cidr: '10.43.0.0/16',
      ingress: 'traefik',
      storage_class: 'local-path',
      agent_mode: 'full',
      secrets_encryption: true,
      etcd_snapshots: { disabled: false },
      version: 'v1.31.4+k3s1',
    });
  });

  it('includes an enabled S3 group, lists and integers', () => {
    const values = {
      ...defaultValues(k3s),
      tls_sans: 'k8s.example.com\n192.0.2.10\nk8s.example.com',
      'etcd_snapshots.schedule': '0 */6 * * *',
      'etcd_snapshots.retention': '10',
      'etcd_snapshots.s3': true,
      'etcd_snapshots.s3.endpoint': 'minio:9000',
      'etcd_snapshots.s3.bucket': 'etcd-backups',
    };
    const cfg = buildConfig(k3s, values);
    expect(cfg['tls_sans']).toEqual(['k8s.example.com', '192.0.2.10']);
    expect(cfg['etcd_snapshots']).toEqual({
      schedule: '0 */6 * * *',
      retention: 10,
      disabled: false,
      s3: { endpoint: 'minio:9000', bucket: 'etcd-backups', insecure: false },
    });
  });

  it('round-trips an existing configuration', () => {
    const cfg = {
      cni: 'none',
      cluster_cidr: '10.10.0.0/16',
      tls_sans: ['a.example.com'],
      etcd_snapshots: { s3: { endpoint: 's3.example.com', bucket: 'bkp' } },
    };
    const values = valuesFromConfig(k3s, cfg);
    expect(values['cni']).toBe('none');
    expect(values['tls_sans']).toBe('a.example.com');
    expect(values['etcd_snapshots.s3']).toBe(true);
    expect(values['etcd_snapshots.s3.bucket']).toBe('bkp');
  });

  it.each([
    { name: 'defaults are valid', patch: {}, errors: {} },
    {
      name: 'overlapping networks',
      patch: { service_cidr: '10.42.0.0/16' },
      errors: { service_cidr: 'Service-Netz und Pod-Netz überlappen sich. Wähle getrennte Netze.' },
    },
    {
      name: 'host bits set',
      patch: { cluster_cidr: '10.42.1.0/16' },
      errors: { cluster_cidr: expect.stringContaining('Host-Bits') },
    },
    {
      name: 'cluster DNS outside service network',
      patch: { cluster_dns: '10.42.0.10' },
      errors: { cluster_dns: expect.stringContaining('Service-Netz') },
    },
    { name: 'cluster DNS inside', patch: { cluster_dns: '10.43.0.10' }, errors: {} },
    {
      name: 'bad cron and retention',
      patch: { 'etcd_snapshots.schedule': 'daily', 'etcd_snapshots.retention': '5000' },
      errors: {
        'etcd_snapshots.schedule': expect.stringContaining('Cron'),
        'etcd_snapshots.retention': 'Gib eine Zahl von 0 bis 1000 ein.',
      },
    },
    {
      name: 'enabled S3 needs endpoint and bucket',
      patch: { 'etcd_snapshots.s3': true, 'etcd_snapshots.s3.endpoint': 'https://x' },
      errors: {
        'etcd_snapshots.s3.endpoint': expect.stringContaining('Endpunkt'),
        'etcd_snapshots.s3.bucket': 'Gib einen Wert ein.',
      },
    },
    {
      name: 'switched-off S3 is not validated',
      patch: { 'etcd_snapshots.s3': false, 'etcd_snapshots.s3.bucket': 'X' },
      errors: {},
    },
    {
      name: 'bad bucket pattern and SAN',
      patch: {
        'etcd_snapshots.s3': true,
        'etcd_snapshots.s3.endpoint': 's3.example.com',
        'etcd_snapshots.s3.bucket': 'Bad_Bucket',
        tls_sans: 'ok.example.com\nbad_name',
      },
      errors: {
        'etcd_snapshots.s3.bucket': 'Der Wert hat nicht das erwartete Format.',
        tls_sans: expect.stringContaining('bad_name'),
      },
    },
    {
      name: 'server url',
      patch: { server_url: 'http://lb:6443' },
      errors: { server_url: 'Gib die Adresse als https://host:port ein.' },
    },
  ])('validateValues: $name', ({ patch, errors }) => {
    expect(
      validateValues(k3s, {
        ...defaultValues(k3s),
        ...(patch as Record<string, string | boolean>),
      }),
    ).toEqual(errors);
  });

  it('knows which fields are inactive', () => {
    const values = defaultValues(k3s);
    expect(isInactive(k3s, values, 'etcd_snapshots.s3.bucket')).toBe(true);
    expect(
      isInactive(k3s, { ...values, 'etcd_snapshots.s3': true }, 'etcd_snapshots.s3.bucket'),
    ).toBe(false);
    expect(isInactive(k3s, values, 'cni')).toBe(false);
  });

  it('splits list values on lines and commas', () => {
    expect(listItems(' a, b\n\nc ')).toEqual(['a', 'b', 'c']);
    expect(listItems(true)).toEqual([]);
  });

  it.each([
    '(a+)+$',
    '(a*)*',
    '(a+)*',
    '(?:a+){2,}',
    '((a+)b)+',
    '(a+?)+',
    '(a|aa)+',
    '([a-zA-Z]+)*$',
    '(.*a){20}',
    '(a)\\1+',
    '(?<a>x)\\k<a>',
    'a)|(?:b',
    '(unclosed',
    '[unclosed',
    'a'.repeat(257),
    '(?<unclosed',
  ])('rejects hostile or malformed schema pattern %s without compiling', (pattern) => {
    expect(isSafePattern(pattern)).toBe(false);
    const fields = parseConfigSchema(
      JSON.stringify({
        type: 'object',
        properties: {
          s: { type: 'string', pattern },
          l: { type: 'array', items: { type: 'string', pattern } },
        },
      }),
    );
    expect(find(fields, 's')?.pattern).toBeUndefined();
    expect(find(fields, 'l')?.pattern).toBeUndefined();
    expect(validateValues(fields, { s: 'a'.repeat(50) + '!', l: 'a'.repeat(50) + '!' })).toEqual({});
  });

  it.each([
    '^[A-Za-z0-9][A-Za-z0-9-]{0,14}$',
    '^[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){31}$',
    '^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$',
    '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$',
    '\\\\1',
  ])('accepts safe schema pattern %s', (pattern) => {
    expect(isSafePattern(pattern)).toBe(true);
    const fields = parseConfigSchema(
      JSON.stringify({
        type: 'object',
        properties: { s: { type: 'string', pattern } },
      }),
    );
    expect(find(fields, 's')?.pattern).toBeInstanceOf(RegExp);
  });
});
