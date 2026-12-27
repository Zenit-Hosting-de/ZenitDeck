import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  computed,
  inject,
  input,
  linkedSignal,
  output,
  resource,
  signal,
} from '@angular/core';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZSpecList,
  ZTabGroup,
  ZTabPanel,
  type ZSpecItem,
} from 'zenit-ui';
import { formatDateTime } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { explorerError } from './explorer-errors';
import { K8sExplorerApi } from './k8s-explorer-api';
import { K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { ObjectEvents } from './object-events';
import {
  objectIdentity,
  objectLabels,
  objectOwners,
  objectPhase,
  podContainers,
  specReplicas,
} from './object-view';
import { PodExec } from './pod-exec';
import { PodLogs } from './pod-logs';
import { ResourceActions } from './resource-actions';
import { objectMeta } from './resource-table';
import { can, canRestart, canScale, isPod, isSecret, type ResourceType } from './resource-types';
import { SecretValues } from './secret-values';
import { YamlPanel } from './yaml-panel';
import { TEXTE } from '../../i18n/texte';

/** Facts of the object head. */
export function objectFacts(
  json: string,
  kind: string,
  resourceVersion: string,
  locale: string,
): ZSpecItem[] {
  const F = TEXTE.k8sExplorer.detail.fakten;
  const meta = objectMeta(json);
  const items: ZSpecItem[] = [{ term: F.art, value: kind }];
  if (meta.namespace) {
    items.push({ term: F.namespace, value: meta.namespace, mono: true });
  }
  if (meta.createdAt) {
    items.push({ term: F.erstellt, value: formatDateTime(meta.createdAt, locale) });
  }
  const phase = objectPhase(json);
  if (phase) {
    items.push({ term: F.phase, value: phase });
  }
  const replicas = specReplicas(json);
  if (replicas !== undefined) {
    items.push({ term: F.replicas, value: String(replicas), mono: true });
  }
  const owners = objectOwners(json);
  if (owners.length > 0) {
    items.push({ term: F.besitzer, value: owners.join(', '), mono: true });
  }
  const labels = objectLabels(json);
  items.push({
    term: F.labels,
    value: labels.length > 0 ? labels.join(', ') : TEXTE.k8sExplorer.detail.keineLabels,
    mono: labels.length > 0,
  });
  if (resourceVersion) {
    items.push({ term: F.version, value: resourceVersion, mono: true });
  }
  return items;
}

/**
 * Detail of one object: facts, actions (scale, restart, delete), and tabs
 * YAML (view, edit, dry run, apply), Ereignisse, for pods Logs and
 * Terminal, for Secrets Werte (masked, reveal one by one).
 */
@Component({
  selector: 'app-k8s-resource-detail',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ObjectEvents,
    PodExec,
    PodLogs,
    SecretValues,
    YamlPanel,
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZSpecList,
    ZTabGroup,
    ZTabPanel,
  ],
  template: `
    <div class="z-stack">
      <div class="z-cluster">
        <button zBtn="ghost" size="sm" type="button" (click)="back.emit()">
          <z-icon name="arrow_back" />{{ TX.zurueck }}
        </button>
      </div>
      @if (loadError(); as e) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler" data-testid="k8s-detail-error">
          {{ e.message }}
          @if (e.detail) {
            <span class="mono-sm">{{ e.detail }}</span>
          }
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="object.reload()">
            {{ TX.erneutLaden }}
          </button>
        </z-alert>
      }
      <z-panel [title]="name()" titleMono headingLevel="3" [busy]="object.isLoading()">
        <ng-container zPanelActions>
          @if (object.hasValue() && object.value().masked) {
            <z-badge status="info">{{ TX.liste.maskiert }}</z-badge>
          }
          @if (canChange()) {
            @if (scalable()) {
              <button zBtn="secondary" size="sm" type="button" (click)="scale()">
                <z-icon name="unfold_more" />{{ A.skalieren }}
              </button>
            }
            @if (restartable()) {
              <button zBtn="secondary" size="sm" type="button" (click)="restart()">
                <z-icon name="restart_alt" />{{ A.neustart }}
              </button>
            }
            @if (deletable()) {
              <button zBtn="danger" size="sm" type="button" (click)="remove()">
                <z-icon name="delete" />{{ A.loeschen }}
              </button>
            }
          }
        </ng-container>
        @if (object.hasValue()) {
          <z-spec-list [items]="facts()" />
        } @else if (object.isLoading()) {
          <z-skeleton width="50%" />
        }
      </z-panel>

      @if (object.hasValue()) {
        <z-tab-group [ariaLabel]="T.ansichten" [(value)]="tab" keepAlive>
          <z-tab-panel value="yaml" [label]="T.tabs.yaml">
            <app-k8s-yaml-panel
              [clusterId]="clusterId()"
              [namespace]="namespace()"
              [yaml]="object.value().yaml"
              [label]="TX.yaml.ansicht(kind(), name())"
              [canChange]="canChange()"
              [masked]="object.value().masked"
              (applied)="object.reload()"
            />
          </z-tab-panel>
          <z-tab-panel value="events" [label]="T.tabs.ereignisse">
            @if (opened().has('events')) {
              <app-k8s-object-events
                [clusterId]="clusterId()"
                [namespace]="namespace()"
                [kind]="kind()"
                [name]="name()"
                [uid]="identity().uid"
              />
            }
          </z-tab-panel>
          @if (pod()) {
            <z-tab-panel value="logs" [label]="T.tabs.logs">
              @if (opened().has('logs')) {
                <app-k8s-pod-logs
                  [clusterId]="clusterId()"
                  [namespace]="namespace()"
                  [pod]="name()"
                  [containers]="containers()"
                />
              }
            </z-tab-panel>
          }
          @if (pod() && canExec()) {
            <z-tab-panel value="terminal" [label]="T.tabs.terminal">
              @if (opened().has('terminal')) {
                <app-k8s-pod-exec
                  [clusterId]="clusterId()"
                  [namespace]="namespace()"
                  [pod]="name()"
                  [containers]="containers()"
                />
              }
            </z-tab-panel>
          }
          @if (secret()) {
            <z-tab-panel value="values" [label]="T.tabs.werte">
              <app-k8s-secret-values
                [clusterId]="clusterId()"
                [namespace]="namespace()"
                [name]="name()"
                [keys]="object.value().secretKeys"
                [canReveal]="canOperate()"
              />
            </z-tab-panel>
          }
        </z-tab-group>
      }
    </div>
  `,
})
export class ResourceDetail {
  readonly clusterId = input.required<string>();
  readonly type = input.required<ResourceType>();
  readonly namespace = input('');
  readonly name = input.required<string>();
  /** True if the user may change objects (operator, cluster not readonly). */
  readonly canChange = input(false);
  /** True for operators and admins (reveal Secret values). */
  readonly canOperate = input(false);
  /** Emits when the user goes back to the list (or the object was deleted). */
  readonly back = output<void>();

  private readonly api = inject(K8sExplorerApi);
  private readonly actions = inject(ResourceActions);
  private readonly settings = inject(K8S_EXPLORER_SETTINGS);
  private readonly locale = inject(APP_SETTINGS).locale;

  protected readonly T = TEXTE.k8sExplorer.detail;
  protected readonly TX = TEXTE.k8sExplorer;
  protected readonly A = TEXTE.k8sExplorer.aktionen;
  protected readonly tab = signal('yaml');
  /** Tabs opened at least once; their content loads on the first visit. */
  protected readonly opened = linkedSignal<string, ReadonlySet<string>>({
    source: this.tab,
    computation: (tab, previous) => new Set([...(previous?.value ?? []), tab]),
  });

  private destroyed = false;
  private objectSeq = 0;

  protected readonly object = resource({
    params: () => ({
      clusterId: this.clusterId(),
      gvr: this.type().gvr,
      namespace: this.namespace(),
      name: this.name(),
    }),
    loader: async ({ params, abortSignal }) => {
      const seq = ++this.objectSeq;
      const res = await this.api.get(
        params.clusterId,
        { gvr: params.gvr, namespace: params.namespace, name: params.name },
        abortSignal,
      );
      if (
        this.destroyed ||
        abortSignal.aborted ||
        seq !== this.objectSeq ||
        !this.isCurrentParams(params)
      ) {
        throw abortSignal.reason ?? new DOMException('Aborted', 'AbortError');
      }
      return res;
    },
  });

  constructor() {
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.objectSeq++;
    });
  }

  protected readonly json = computed(() =>
    this.object.hasValue() ? this.object.value().json : '{}',
  );
  protected readonly identity = computed(() => objectIdentity(this.json()));
  protected readonly kind = computed(
    () =>
      (this.object.hasValue() ? this.object.value().kind : '') ||
      this.identity().kind ||
      this.type().kind,
  );
  protected readonly facts = computed(() =>
    objectFacts(
      this.json(),
      this.kind(),
      this.object.hasValue() ? this.object.value().resourceVersion : '',
      this.locale,
    ),
  );
  protected readonly pod = computed(() => isPod(this.type()));
  protected readonly secret = computed(() => isSecret(this.type()));
  protected readonly containers = computed(() => podContainers(this.json()));
  protected readonly canExec = computed(() => this.canChange() && this.canOperate());
  protected readonly scalable = computed(() => canScale(this.type()));
  protected readonly restartable = computed(() => canRestart(this.type(), this.settings));
  protected readonly deletable = computed(() => can(this.type(), 'delete'));
  protected readonly loadError = computed(() => {
    const err = this.object.error();
    return err ? explorerError(err) : undefined;
  });

  protected async scale(): Promise<void> {
    const target = this.target();
    if (
      (await this.actions.scale(target, specReplicas(this.json()))) &&
      !this.destroyed &&
      this.isCurrentTarget(target)
    ) {
      this.object.reload();
    }
  }

  protected async restart(): Promise<void> {
    const target = this.target();
    if (
      (await this.actions.restart(target)) &&
      !this.destroyed &&
      this.isCurrentTarget(target)
    ) {
      this.object.reload();
    }
  }

  protected async remove(): Promise<void> {
    const target = this.target();
    if (
      (await this.actions.delete(target)) &&
      !this.destroyed &&
      this.isCurrentTarget(target)
    ) {
      this.back.emit();
    }
  }

  private target() {
    return {
      clusterId: this.clusterId(),
      type: this.type(),
      namespace: this.namespace(),
      name: this.name(),
    };
  }

  private isCurrentParams(params: {
    clusterId: string;
    gvr: { group: string; version: string; resource: string };
    namespace: string;
    name: string;
  }): boolean {
    const gvr = this.type().gvr;
    return (
      this.clusterId() === params.clusterId &&
      this.namespace() === params.namespace &&
      this.name() === params.name &&
      gvr.group === params.gvr.group &&
      gvr.version === params.gvr.version &&
      gvr.resource === params.gvr.resource
    );
  }

  private isCurrentTarget(target: ReturnType<ResourceDetail['target']>): boolean {
    return this.isCurrentParams({
      clusterId: target.clusterId,
      gvr: target.type.gvr,
      namespace: target.namespace,
      name: target.name,
    });
  }
}
