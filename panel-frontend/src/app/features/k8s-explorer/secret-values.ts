import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  inject,
  input,
  signal,
} from '@angular/core';
import {
  ZAlert,
  ZButton,
  ZEmptyState,
  ZIcon,
  ZInput,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { explorerErrorText } from './explorer-errors';
import { K8sExplorerApi } from './k8s-explorer-api';
import { K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { TEXTE } from '../../i18n/texte';

/** A revealed value. */
interface Revealed {
  readonly value: string;
  readonly binary: boolean;
}

/**
 * The keys of a Secret with masked values. "Aufdecken" reveals one value
 * (RevealSecret: operator, audited, fresh second factor via StepUp when the
 * panel asks for it) in a read-only field; it is hidden again by
 * "Verbergen", after `secretRevealHideMs` or when the view closes. Values
 * are never cached beyond that.
 */
@Component({
  selector: 'app-k8s-secret-values',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [ZAlert, ZButton, ZEmptyState, ZIcon, ZInput, ZTable, ZTableContainer],
  template: `
    <div class="z-stack">
      <p class="body-sm z-muted">{{ T.hinweis }}</p>
      @if (!canReveal()) {
        <z-alert status="neutral" icon="lock">{{ T.keineBerechtigung }}</z-alert>
      }
      @if (keys().length === 0) {
        <z-empty-state [title]="T.leer" />
      } @else {
        <z-table-container [ariaLabel]="T.region">
          <table zTable>
            <thead>
              <tr>
                <th>{{ T.schluessel }}</th>
                <th>{{ T.wert }}</th>
                <th>
                  <span class="z-visually-hidden">{{ TX.liste.aktionen }}</span>
                </th>
              </tr>
            </thead>
            <tbody>
              @for (key of keys(); track key) {
                <tr data-testid="k8s-secret-row">
                  <td class="mono-sm">{{ key }}</td>
                  <td>
                    @if (revealed()[key]; as r) {
                      <input
                        zInput
                        mono
                        readonly
                        data-testid="k8s-secret-value"
                        [attr.aria-label]="key"
                        [value]="r.value"
                        (focus)="$any($event.target).select()"
                      />
                      @if (r.binary) {
                        <span class="caption z-subtle">{{ T.binaer }}</span>
                      }
                    } @else {
                      <span class="mono-sm z-subtle" data-testid="k8s-secret-masked">{{
                        T.maskiert
                      }}</span>
                    }
                  </td>
                  <td>
                    <div class="z-cluster">
                      @if (revealed()[key]; as r) {
                        <button zBtn="ghost" size="sm" type="button" (click)="copy(r.value)">
                          <z-icon name="content_copy" />{{ T.kopieren }}
                        </button>
                        <button
                          zBtn="secondary"
                          size="sm"
                          type="button"
                          [attr.aria-label]="T.verbergenLabel(key)"
                          (click)="hide(key)"
                        >
                          <z-icon name="visibility_off" />{{ T.verbergen }}
                        </button>
                      } @else if (canReveal()) {
                        <button
                          zBtn="secondary"
                          size="sm"
                          type="button"
                          [attr.aria-label]="T.aufdeckenLabel(key)"
                          [loading]="busy() === key"
                          (click)="reveal(key)"
                        >
                          <z-icon name="visibility" />{{ T.aufdecken }}
                        </button>
                      }
                    </div>
                  </td>
                </tr>
              }
            </tbody>
          </table>
        </z-table-container>
        @if (hideSeconds > 0) {
          <p class="caption z-subtle">{{ T.automatischVerborgen(hideSeconds) }}</p>
        }
      }
    </div>
  `,
})
export class SecretValues {
  readonly clusterId = input.required<string>();
  readonly namespace = input.required<string>();
  readonly name = input.required<string>();
  readonly keys = input.required<readonly string[]>();
  /** True for operators and admins. */
  readonly canReveal = input(false);

  private readonly api = inject(K8sExplorerApi);
  private readonly stepUp = inject(StepUp);
  private readonly toast = inject(ZToast);
  private readonly hideMs = inject(K8S_EXPLORER_SETTINGS).secretRevealHideMs;

  protected readonly T = TEXTE.k8sExplorer.geheimnisse;
  protected readonly TX = TEXTE.k8sExplorer;
  protected readonly hideSeconds = Math.round(this.hideMs / 1000);
  protected readonly revealed = signal<Readonly<Record<string, Revealed>>>({});
  protected readonly busy = signal('');
  private readonly timers = new Map<string, ReturnType<typeof setTimeout>>();
  private destroyed = false;

  constructor() {
    inject(DestroyRef).onDestroy(() => {
      this.destroyed = true;
      this.timers.forEach((t) => clearTimeout(t));
      this.timers.clear();
      this.revealed.set({});
    });
  }

  async reveal(key: string): Promise<void> {
    const clusterId = this.clusterId();
    const namespace = this.namespace();
    const name = this.name();
    this.busy.set(key);
    try {
      const res = await this.stepUp.run(() => this.api.reveal(clusterId, namespace, name, key));
      if (
        this.destroyed ||
        this.clusterId() !== clusterId ||
        this.namespace() !== namespace ||
        this.name() !== name
      ) {
        return;
      }
      const shown: Revealed = res.isUtf8
        ? { value: res.value, binary: false }
        : { value: res.valueBase64, binary: true };
      this.revealed.update((r) => ({ ...r, [key]: shown }));
      if (this.hideMs > 0) {
        clearTimeout(this.timers.get(key));
        this.timers.set(
          key,
          setTimeout(() => this.hide(key), this.hideMs),
        );
      }
    } catch (err) {
      if (!this.destroyed && !(err instanceof StepUpCanceledError)) {
        this.toast.error(explorerErrorText(err), { title: this.T.aufdeckenFehler });
      }
    } finally {
      if (!this.destroyed) {
        this.busy.set('');
      }
    }
  }

  hide(key: string): void {
    clearTimeout(this.timers.get(key));
    this.timers.delete(key);
    if (this.destroyed) {
      return;
    }
    this.revealed.update((r) => {
      const next = { ...r };
      delete next[key];
      return next;
    });
  }

  protected async copy(value: string): Promise<void> {
    try {
      await navigator.clipboard.writeText(value);
      this.toast.success(this.T.kopiert);
    } catch {
      this.toast.error(this.T.kopierenFehler);
    }
  }
}
