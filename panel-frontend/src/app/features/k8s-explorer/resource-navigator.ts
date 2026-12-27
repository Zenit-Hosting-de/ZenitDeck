import { ChangeDetectionStrategy, Component, computed, input, output, signal } from '@angular/core';
import { ZButton, ZInput, ZInputGroup } from 'zenit-ui';
import { CUSTOM_CATEGORY, filterCategories, type ResourceCategory } from './resource-types';
import { TEXTE } from '../../i18n/texte';

/** A heading block of the navigator. */
interface NavSection {
  readonly key: string;
  readonly heading: string;
  /** Sub heading (API group of custom resources); empty otherwise. */
  readonly sub: string;
  readonly category: ResourceCategory;
}

/**
 * Resource type navigator of the explorer: a filter field and the types
 * grouped as Workloads, Netzwerk, Konfiguration, Speicher, Cluster and
 * Custom Resources (by API group, from ListAPIResources). Each type is a
 * button; the selected one carries `aria-current="true"`.
 */
@Component({
  selector: 'app-k8s-resource-nav',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZButton, ZInput, ZInputGroup],
  template: `
    <nav class="z-stack k8s-nav" [attr.aria-label]="T.region">
      <z-input-group icon="search">
        <input
          zInput
          type="search"
          [attr.aria-label]="T.filter"
          [placeholder]="T.filterPlatzhalter"
          [value]="filter()"
          (input)="filter.set($any($event.target).value)"
        />
      </z-input-group>
      @for (section of sections(); track section.key) {
        <div class="z-stack k8s-nav__group">
          @if (section.heading) {
            <h3 class="title-sm">{{ section.heading }}</h3>
          }
          @if (section.sub) {
            <span class="caption z-muted mono-sm">{{ section.sub }}</span>
          }
          <ul class="k8s-nav__list" role="list">
            @for (type of section.category.types; track type.key) {
              <li>
                <button
                  zBtn="ghost"
                  size="sm"
                  type="button"
                  class="k8s-nav__item"
                  data-testid="k8s-nav-item"
                  [attr.aria-current]="type.key === selected() ? 'true' : null"
                  [class.k8s-nav__item--active]="type.key === selected()"
                  [attr.title]="
                    type.gvr.group ? type.gvr.resource + '.' + type.gvr.group : type.gvr.resource
                  "
                  (click)="picked.emit(type.key)"
                >
                  {{ type.label }}
                </button>
              </li>
            }
          </ul>
        </div>
      } @empty {
        <p class="body-sm z-muted">{{ T.keinTreffer }}</p>
      }
    </nav>
  `,
  styles: `
    .k8s-nav__list {
      list-style: none;
      margin: 0;
      padding: 0;
      display: grid;
      gap: var(--space-1);
    }
    .k8s-nav__item {
      inline-size: 100%;
      justify-content: flex-start;
    }
    .k8s-nav__item--active {
      background: var(--surface-hover);
    }
  `,
})
export class ResourceNavigator {
  /** Categories from `categorize()`. */
  readonly categories = input.required<readonly ResourceCategory[]>();
  /** Key ("group/resource") of the selected type. */
  readonly selected = input('');
  /** Emits the key of the chosen type. */
  readonly picked = output<string>();

  protected readonly T = TEXTE.k8sExplorer.navigator;
  protected readonly filter = signal('');

  protected readonly sections = computed<NavSection[]>(() => {
    const K = TEXTE.k8sExplorer.kategorien;
    let customShown = false;
    return filterCategories(this.categories(), this.filter()).map((c) => {
      const custom = c.id === CUSTOM_CATEGORY;
      const heading = custom && customShown ? '' : (K[c.id] ?? c.id);
      customShown ||= custom;
      return {
        key: `${c.id}/${c.apiGroup}`,
        heading,
        sub: custom ? c.apiGroup : '',
        category: c,
      };
    });
  });
}
