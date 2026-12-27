import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  linkedSignal,
  resource,
  signal,
} from '@angular/core';
import {
  ZAlert,
  ZAlertAction,
  ZButton,
  ZCombobox,
  ZField,
  ZIcon,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  type ZComboOption,
} from 'zenit-ui';
import { Session } from '../../core/auth/session';
import { explorerError } from './explorer-errors';
import { K8sExplorerApi } from './k8s-explorer-api';
import { K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { ResourceDetail } from './resource-detail';
import { ResourceList, type ObjectKey } from './resource-list';
import { ResourceNavigator } from './resource-navigator';
import { categorize, toResourceTypes } from './resource-types';
import { TEXTE } from '../../i18n/texte';

/** Object to open on entry (deep link): type key "group/resource", namespace and name. */
export interface ExplorerFocus {
  readonly key: string;
  readonly namespace: string;
  readonly name: string;
}

/** Combobox value standing for "all namespaces". */
export const ALL_NAMESPACES = '*';

/** Namespace options: "all" first, then the names (sorted). */
export function namespaceOptions(names: readonly string[]): ZComboOption[] {
  const T = TEXTE.k8sExplorer.namespace;
  return [
    { value: ALL_NAMESPACES, label: T.alle },
    ...[...names].sort().map((n) => ({ value: n, label: n })),
  ];
}

/**
 * Tab "Ressourcen" of the Kubernetes cluster detail (embed as
 * `<app-k8s-explorer-tab [clusterId]="id()" [readonly]="readonly" />` in a
 * `z-tab-panel`): resource type navigator (from ListAPIResources), namespace
 * selector, the live table of the chosen type and, after a click on a name,
 * the object detail in place of the table. `focus` (from a deep link) selects
 * a type and namespace and opens one object.
 *
 * Writes are offered to operators and admins unless `readonly` (cluster
 * imported in mode readonly); Kubernetes RBAC of the impersonated user
 * decides in the end.
 */
@Component({
  selector: 'app-k8s-explorer-tab',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ResourceDetail,
    ResourceList,
    ResourceNavigator,
    ZAlert,
    ZAlertAction,
    ZButton,
    ZCombobox,
    ZField,
    ZIcon,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
  ],
  template: `
    <div class="z-stack">
      @if (readonly()) {
        <z-alert status="neutral" icon="visibility">{{ T.nurLesenHinweis }}</z-alert>
      }
      @if (typesError(); as e) {
        <z-alert status="danger" icon="error" [title]="N.ladeFehler" data-testid="k8s-types-error">
          {{ e.message }}
          @if (e.detail) {
            <span class="mono-sm">{{ e.detail }}</span>
          }
          <button
            zAlertAction
            zBtn="secondary"
            size="sm"
            type="button"
            (click)="apiResources.reload()"
          >
            {{ T.erneutLaden }}
          </button>
        </z-alert>
      }
      @if (failedGroups()) {
        <z-alert status="warning" icon="warning">{{ N.gruppenFehler(failedGroups()) }}</z-alert>
      }
      <div class="k8s-explorer">
        <z-panel [title]="N.titel" headingLevel="3" [busy]="apiResources.isLoading()">
          <ng-container zPanelActions>
            <button
              zBtn="ghost"
              iconOnly
              size="sm"
              type="button"
              [attr.aria-label]="N.aktualisieren"
              [loading]="apiResources.isLoading()"
              (click)="refreshTypes()"
            >
              <z-icon name="refresh" />
            </button>
          </ng-container>
          @if (categories().length > 0) {
            <app-k8s-resource-nav
              [categories]="categories()"
              [selected]="selectedKey()"
              (picked)="selectType($event)"
            />
          } @else if (apiResources.isLoading()) {
            <div class="z-stack" [attr.aria-label]="N.laedt">
              <z-skeleton width="80%" />
              <z-skeleton width="60%" />
              <z-skeleton width="70%" />
            </div>
          }
        </z-panel>

        <div class="z-stack k8s-explorer__main">
          @if (selectedType(); as type) {
            @if (type.namespaced) {
              <z-field
                [label]="NS.label"
                for="k8s-explorer-namespace"
                [error]="namespaceInvalid() ? NS.ungueltig : ''"
              >
                <z-combobox
                  inputId="k8s-explorer-namespace"
                  allowCustom
                  [options]="namespaceChoices()"
                  [placeholder]="NS.platzhalter"
                  [emptyText]="NS.keinTreffer"
                  [value]="namespaceValue()"
                  (valueChange)="setNamespace($event)"
                />
              </z-field>
            }
            @if (openedObject(); as o) {
              <app-k8s-resource-detail
                [clusterId]="clusterId()"
                [type]="type"
                [namespace]="o.namespace"
                [name]="o.name"
                [canChange]="canChange()"
                [canOperate]="session.canOperate()"
                (back)="opened.set(undefined)"
              />
            } @else {
              <app-k8s-resource-list
                [clusterId]="clusterId()"
                [type]="type"
                [namespace]="namespace()"
                [canChange]="canChange()"
                (open)="opened.set($event)"
              />
            }
          }
        </div>
      </div>
    </div>
  `,
  styles: `
    .k8s-explorer {
      display: grid;
      gap: var(--space-5);
      grid-template-columns: minmax(0, 1fr);
      align-items: start;
    }
    @media (min-width: 900px) {
      .k8s-explorer {
        grid-template-columns: minmax(calc(var(--space-9) * 3), 1fr) minmax(0, 4fr);
      }
    }
  `,
})
export class K8sExplorerTab {
  /** Id of the Kubernetes cluster. */
  readonly clusterId = input.required<string>();
  /** True when the cluster was imported in mode readonly (no writes offered). */
  readonly readonly = input(false);
  /** Object to open on entry; a new value opens that object again. */
  readonly focus = input<ExplorerFocus | undefined>(undefined);

  private readonly api = inject(K8sExplorerApi);
  private readonly settings = inject(K8S_EXPLORER_SETTINGS);
  protected readonly session = inject(Session);

  protected readonly T = TEXTE.k8sExplorer;
  protected readonly N = TEXTE.k8sExplorer.navigator;
  protected readonly NS = TEXTE.k8sExplorer.namespace;
  private readonly namespacePattern = new RegExp(this.settings.namespacePattern);
  private readonly refresh = signal(false);

  protected readonly apiResources = resource({
    params: () => ({ clusterId: this.clusterId(), refresh: this.refresh() }),
    loader: ({ params, abortSignal }) =>
      this.api.apiResources(params.clusterId, params.refresh, abortSignal),
  });

  protected readonly namespaces = resource({
    params: () => ({ clusterId: this.clusterId() }),
    loader: async ({ params, abortSignal }) => {
      const res = await this.api.list(
        params.clusterId,
        { group: '', version: 'v1', resource: 'namespaces' },
        { namespace: '', limit: this.settings.namespaceListLimit },
        abortSignal,
      );
      return res.items.map((i) => i.name);
    },
  });

  protected readonly types = computed(() =>
    this.apiResources.hasValue()
      ? toResourceTypes(this.apiResources.value().resources, this.settings)
      : [],
  );
  protected readonly categories = computed(() => categorize(this.types(), this.settings));
  protected readonly selectedKey = linkedSignal(
    () => this.focus()?.key ?? this.settings.defaultResource,
  );
  protected readonly selectedType = computed(() => {
    const types = this.types();
    return types.find((t) => t.key === this.selectedKey()) ?? this.categories()[0]?.types[0];
  });
  protected readonly namespace = linkedSignal(() => this.focus()?.namespace ?? '');
  protected readonly namespaceInvalid = signal(false);
  protected readonly namespaceValue = computed(() => this.namespace() || ALL_NAMESPACES);
  protected readonly namespaceChoices = computed(() =>
    // A user without list permission on namespaces still types a name.
    namespaceOptions(this.namespaces.hasValue() ? this.namespaces.value() : []),
  );
  /**
   * Object shown in the detail; reset when type or namespace change. A new
   * `focus` opens its object while type and namespace still match it.
   */
  protected readonly opened = linkedSignal<
    { key: string; namespace: string; cluster: string; focus: ExplorerFocus | undefined },
    ObjectKey | undefined
  >({
    source: () => ({
      key: this.selectedKey(),
      namespace: this.namespace(),
      cluster: this.clusterId(),
      focus: this.focus(),
    }),
    computation: (src, previous) => {
      const f = src.focus;
      const fresh = !previous || previous.source.focus !== f;
      return f && fresh && f.key === src.key && f.namespace === src.namespace
        ? { namespace: f.namespace, name: f.name }
        : undefined;
    },
  });
  /** The opened object, once the type it belongs to is the shown one. */
  protected readonly openedObject = computed(() =>
    this.selectedType()?.key === this.selectedKey() ? this.opened() : undefined,
  );

  protected readonly canChange = computed(() => this.session.canWrite() && !this.readonly());
  protected readonly failedGroups = computed(() =>
    this.apiResources.hasValue() ? this.apiResources.value().failedGroups.join(', ') : '',
  );
  protected readonly typesError = computed(() => {
    const err = this.apiResources.error();
    return err ? explorerError(err) : undefined;
  });

  protected selectType(key: string): void {
    this.selectedKey.set(key);
  }

  protected setNamespace(value: string): void {
    const v = value.trim();
    if (v === '' || v === ALL_NAMESPACES) {
      this.namespaceInvalid.set(false);
      this.namespace.set('');
      return;
    }
    const valid = this.namespacePattern.test(v);
    this.namespaceInvalid.set(!valid);
    if (valid) {
      this.namespace.set(v);
    }
  }

  protected refreshTypes(): void {
    if (this.refresh()) {
      this.apiResources.reload();
    } else {
      this.refresh.set(true);
    }
  }
}
