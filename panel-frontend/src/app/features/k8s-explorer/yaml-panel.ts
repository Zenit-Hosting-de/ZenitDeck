import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  output,
  signal,
} from '@angular/core';
import { ZAlert, ZButton, ZCheckbox, ZIcon, ZToast } from 'zenit-ui';
import type { K8sApplyResult } from '../../../gen/zenitdeck/api/v1/k8sresources_pb';
import { formatBytes } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { PhCodeEditor } from '../../placeholders/code-editor/code-editor';
import { PhDiffView } from '../../placeholders/diff-view/diff-view';
import { explorerError, explorerErrorText, type ExplorerErrorView } from './explorer-errors';
import { K8sExplorerApi } from './k8s-explorer-api';
import { K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { lineDiff, utf8Length } from './object-view';
import { TEXTE } from '../../i18n/texte';

/** Step of the edit flow. */
export type YamlStep = 'view' | 'edit' | 'checked';

/** German lines of the apply results (one per document). */
export function resultLines(
  results: readonly K8sApplyResult[],
): { text: string; failed: boolean }[] {
  const T = TEXTE.k8sExplorer.yaml;
  return results.map((r) => ({
    text: r.error ? T.ergebnisFehler(r.kind, r.name, r.error) : T.ergebnis(r.kind, r.name),
    failed: r.error !== '',
  }));
}

/**
 * YAML of an object: read-only view, edit mode ("Bearbeiten"), check with a
 * server-side dry run ("Prüfen (Dry-Run)": per-document result plus the diff
 * against the loaded YAML) and "Anwenden" (server-side apply). Masked
 * Secrets cannot be edited, so the mask never becomes a value.
 */
@Component({
  selector: 'app-k8s-yaml-panel',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [PhCodeEditor, PhDiffView, ZAlert, ZButton, ZCheckbox, ZIcon],
  template: `
    <div class="z-stack">
      @if (masked() && canChange()) {
        <z-alert status="info" icon="lock">{{ T.maskiert }}</z-alert>
      }
      @if (error(); as e) {
        <z-alert status="danger" icon="error" [title]="T.pruefungFehler" data-testid="yaml-error">
          {{ e.message }}
          @if (e.detail) {
            <span class="mono-sm">{{ e.detail }}</span>
          }
        </z-alert>
      }
      @if (notice()) {
        <z-alert status="info" icon="info">{{ notice() }}</z-alert>
      }
      @if (results().length > 0) {
        <ul class="body-sm k8s-yaml__results" data-testid="yaml-results">
          @for (r of results(); track $index) {
            <li [class.k8s-yaml__failed]="r.failed">{{ r.text }}</li>
          }
        </ul>
      }

      @switch (step()) {
        @case ('view') {
          <div class="z-cluster">
            @if (editable()) {
              <button zBtn="secondary" size="sm" type="button" (click)="edit()">
                <z-icon name="edit" />{{ T.bearbeiten }}
              </button>
            }
          </div>
          <app-ph-code-editor readonly [label]="label()" [value]="yaml()" [emptyText]="T.leer" />
        }
        @case ('edit') {
          <app-ph-code-editor
            [label]="T.editor"
            [hint]="T.editorHinweis"
            [error]="tooLarge() ? T.zuGross(maxText) : ''"
            [rows]="24"
            [statusText]="T.status"
            [(value)]="draft"
          />
          <z-checkbox [(checked)]="force" ariaDescribedby="k8s-yaml-force-hint">{{
            T.erzwingen
          }}</z-checkbox>
          <span id="k8s-yaml-force-hint" class="caption z-subtle">{{ T.erzwingenHinweis }}</span>
          <div class="z-cluster">
            <button
              zBtn="primary"
              type="button"
              [loading]="busy()"
              [disabled]="tooLarge()"
              (click)="check()"
            >
              <z-icon name="fact_check" />{{ T.pruefen }}
            </button>
            <button zBtn="ghost" type="button" (click)="cancel()">{{ T.verwerfen }}</button>
          </div>
        }
        @case ('checked') {
          <z-alert status="success" icon="check_circle">{{ T.pruefungOk }}</z-alert>
          @if (diff().truncated) {
            <p class="caption z-subtle">{{ T.diffGekuerzt }}</p>
          }
          <app-ph-diff-view [text]="diff().text" [label]="T.diff" [emptyText]="T.diffLeer" />
          <div class="z-cluster">
            <button zBtn="primary" type="button" [loading]="busy()" (click)="apply()">
              <z-icon name="publish" />{{ T.anwenden }}
            </button>
            <button zBtn="secondary" type="button" (click)="step.set('edit')">
              {{ T.zurueckZumEditor }}
            </button>
            <button zBtn="ghost" type="button" (click)="cancel()">{{ T.verwerfen }}</button>
          </div>
        }
      }
    </div>
  `,
  styles: `
    .k8s-yaml__results {
      margin: 0;
      padding-inline-start: var(--space-5);
    }
    .k8s-yaml__failed {
      color: var(--danger);
    }
  `,
})
export class YamlPanel {
  readonly clusterId = input.required<string>();
  /** Namespace for documents without metadata.namespace. */
  readonly namespace = input('');
  /** The loaded YAML. */
  readonly yaml = input.required<string>();
  /** Accessible name of the read-only view. */
  readonly label = input.required<string>();
  /** True if the user may change the object. */
  readonly canChange = input(false);
  /** True if the panel masked values (Secret): no editing. */
  readonly masked = input(false);
  /** Emits after a successful apply; the caller reloads the object. */
  readonly applied = output<void>();

  private readonly api = inject(K8sExplorerApi);
  private readonly toast = inject(ZToast);
  private readonly settings = inject(K8S_EXPLORER_SETTINGS);

  protected readonly T = TEXTE.k8sExplorer.yaml;
  protected readonly maxText = formatBytes(this.settings.maxYamlBytes, inject(APP_SETTINGS).locale);
  protected readonly step = signal<YamlStep>('view');
  protected readonly draft = signal('');
  protected readonly force = signal(false);
  protected readonly busy = signal(false);
  protected readonly error = signal<ExplorerErrorView | undefined>(undefined);
  protected readonly notice = signal('');
  protected readonly results = signal<{ text: string; failed: boolean }[]>([]);

  protected readonly editable = computed(() => this.canChange() && !this.masked());
  protected readonly tooLarge = computed(
    () => utf8Length(this.draft()) > this.settings.maxYamlBytes,
  );
  protected readonly diff = computed(() =>
    lineDiff(this.yaml(), this.draft(), this.settings.diffMaxLines, {
      before: this.T.diffVorher,
      after: this.T.diffNachher,
    }),
  );

  protected edit(): void {
    this.draft.set(this.yaml());
    this.reset();
    this.step.set('edit');
  }

  protected cancel(): void {
    this.reset();
    this.step.set('view');
  }

  /** Dry run of the draft. */
  async check(): Promise<void> {
    this.reset();
    if (this.draft() === this.yaml()) {
      this.notice.set(this.T.keineAenderung);
      return;
    }
    this.busy.set(true);
    try {
      const res = await this.api.apply(
        this.clusterId(),
        this.draft(),
        this.namespace(),
        true,
        this.force(),
      );
      this.results.set(resultLines(res.results));
      if (res.results.every((r) => !r.error)) {
        this.step.set('checked');
      }
    } catch (err) {
      this.error.set(explorerError(err));
    } finally {
      this.busy.set(false);
    }
  }

  /** Applies the checked draft. */
  async apply(): Promise<void> {
    this.busy.set(true);
    this.error.set(undefined);
    try {
      const res = await this.api.apply(
        this.clusterId(),
        this.draft(),
        this.namespace(),
        false,
        this.force(),
      );
      const failed = res.results.filter((r) => r.error);
      if (failed.length > 0) {
        this.results.set(resultLines(res.results));
        this.step.set('edit');
        this.toast.error(failed.map((r) => r.error).join('; '), { title: this.T.anwendenFehler });
        return;
      }
      const name = res.results.map((r) => r.name).join(', ');
      this.toast.success(this.T.angewendet(name));
      this.reset();
      this.step.set('view');
      this.applied.emit();
    } catch (err) {
      this.toast.error(explorerErrorText(err), { title: this.T.anwendenFehler });
    } finally {
      this.busy.set(false);
    }
  }

  private reset(): void {
    this.error.set(undefined);
    this.notice.set('');
    this.results.set([]);
  }
}
