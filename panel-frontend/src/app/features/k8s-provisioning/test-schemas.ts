/**
 * Copies of the k3s and RKE2 configuration schemas
 * (panel/internal/clustertypes/kubedist/schemas) for the unit tests.
 */

export const K3S_SCHEMA = JSON.stringify({
  $schema: 'https://json-schema.org/draft/2020-12/schema',
  title: 'k3s cluster',
  type: 'object',
  additionalProperties: false,
  required: ['version'],
  properties: {
    version: {
      type: 'string',
      pattern: '^v1\\.[0-9]{1,2}\\.[0-9]{1,3}\\+k3s[0-9]{1,2}$',
      description:
        'Release to install; must be one of the versions allowed by the panel configuration (GetDistributions).',
    },
    cni: {
      type: 'string',
      enum: ['flannel', 'none'],
      default: 'flannel',
    },
    cluster_cidr: {
      type: 'string',
      default: '10.42.0.0/16',
      description: 'Pod network (IPv4 /8../22 or IPv6 /48../112).',
    },
    service_cidr: {
      type: 'string',
      default: '10.43.0.0/16',
      description:
        'Service network (IPv4 /12../24 or IPv6 /48../112), must not overlap cluster_cidr.',
    },
    cluster_dns: {
      type: 'string',
      description: 'Cluster DNS service IP inside service_cidr (optional).',
    },
    ingress: {
      type: 'string',
      enum: ['traefik', 'none'],
      default: 'traefik',
    },
    storage_class: {
      type: 'string',
      enum: ['local-path', 'none'],
      default: 'local-path',
    },
    tls_sans: {
      type: 'array',
      maxItems: 16,
      uniqueItems: true,
      items: {
        type: 'string',
        maxLength: 253,
      },
      description: 'Additional DNS names or IPs of the API server certificate.',
    },
    server_url: {
      type: 'string',
      pattern: '^https://',
      description: 'Optional fixed registration address (load balancer/VIP), https://host:port.',
    },
    agent_mode: {
      type: 'string',
      enum: ['full', 'readonly'],
      default: 'full',
      description: 'Mode of the ZenitDeck cluster agent (SECURITY.md 4.4).',
    },
    secrets_encryption: {
      type: 'boolean',
      default: true,
    },
    etcd_snapshots: {
      type: 'object',
      additionalProperties: false,
      description:
        'Scheduled etcd snapshots of the distribution (written into the node configuration of every control-plane server). S3 credentials are entered separately and stored encrypted.',
      properties: {
        schedule: {
          type: 'string',
          description: 'Five-field cron expression; empty = distribution default.',
        },
        retention: {
          type: 'integer',
          minimum: 0,
          maximum: 1000,
          description: 'Number of scheduled snapshots kept; 0 = distribution default.',
        },
        disabled: {
          type: 'boolean',
          default: false,
        },
        s3: {
          type: 'object',
          additionalProperties: false,
          required: ['endpoint', 'bucket'],
          properties: {
            endpoint: {
              type: 'string',
              description: 'host or host:port without scheme',
            },
            bucket: {
              type: 'string',
              pattern: '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$',
            },
            region: {
              type: 'string',
              maxLength: 32,
            },
            folder: {
              type: 'string',
              maxLength: 128,
            },
            insecure: {
              type: 'boolean',
              default: false,
              description: 'Plain HTTP (trusted networks only).',
            },
          },
        },
      },
    },
  },
});

export const RKE2_SCHEMA = JSON.stringify({
  $schema: 'https://json-schema.org/draft/2020-12/schema',
  title: 'RKE2 cluster',
  type: 'object',
  additionalProperties: false,
  required: ['version'],
  properties: {
    version: {
      type: 'string',
      pattern: '^v1\\.[0-9]{1,2}\\.[0-9]{1,3}\\+rke2r[0-9]{1,2}$',
      description:
        'Release to install; must be one of the versions allowed by the panel configuration (GetDistributions).',
    },
    cni: {
      type: 'string',
      enum: ['canal', 'calico', 'cilium', 'none'],
      default: 'canal',
    },
    cluster_cidr: {
      type: 'string',
      default: '10.42.0.0/16',
      description: 'Pod network (IPv4 /8../22 or IPv6 /48../112).',
    },
    service_cidr: {
      type: 'string',
      default: '10.43.0.0/16',
      description:
        'Service network (IPv4 /12../24 or IPv6 /48../112), must not overlap cluster_cidr.',
    },
    cluster_dns: {
      type: 'string',
      description: 'Cluster DNS service IP inside service_cidr (optional).',
    },
    ingress: {
      type: 'string',
      enum: ['ingress-nginx', 'none'],
      default: 'ingress-nginx',
    },
    storage_class: {
      type: 'string',
      enum: ['none'],
      default: 'none',
    },
    tls_sans: {
      type: 'array',
      maxItems: 16,
      uniqueItems: true,
      items: {
        type: 'string',
        maxLength: 253,
      },
      description: 'Additional DNS names or IPs of the API server certificate.',
    },
    server_url: {
      type: 'string',
      pattern: '^https://',
      description: 'Optional fixed registration address (load balancer/VIP), https://host:port.',
    },
    agent_mode: {
      type: 'string',
      enum: ['full', 'readonly'],
      default: 'full',
      description: 'Mode of the ZenitDeck cluster agent (SECURITY.md 4.4).',
    },
    secrets_encryption: {
      type: 'boolean',
      default: true,
    },
    etcd_snapshots: {
      type: 'object',
      additionalProperties: false,
      description:
        'Scheduled etcd snapshots of the distribution (written into the node configuration of every control-plane server). S3 credentials are entered separately and stored encrypted.',
      properties: {
        schedule: {
          type: 'string',
          description: 'Five-field cron expression; empty = distribution default.',
        },
        retention: {
          type: 'integer',
          minimum: 0,
          maximum: 1000,
          description: 'Number of scheduled snapshots kept; 0 = distribution default.',
        },
        disabled: {
          type: 'boolean',
          default: false,
        },
        s3: {
          type: 'object',
          additionalProperties: false,
          required: ['endpoint', 'bucket'],
          properties: {
            endpoint: {
              type: 'string',
              description: 'host or host:port without scheme',
            },
            bucket: {
              type: 'string',
              pattern: '^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$',
            },
            region: {
              type: 'string',
              maxLength: 32,
            },
            folder: {
              type: 'string',
              maxLength: 128,
            },
            insecure: {
              type: 'boolean',
              default: false,
              description: 'Plain HTTP (trusted networks only).',
            },
          },
        },
      },
    },
  },
});
