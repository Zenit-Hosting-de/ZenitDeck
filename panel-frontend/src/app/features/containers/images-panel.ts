import {
  ChangeDetectionStrategy,
  Component,
  computed,
  inject,
  input,
  resource,
  signal,
} from '@angular/core';
import { firstValueFrom } from 'rxjs';
import {
  ZAlert,
  ZAlertAction,
  ZBadge,
  ZButton,
  ZDialog,
  ZEmptyState,
  ZField,
  ZIcon,
  ZInput,
  ZNum,
  ZPanel,
  ZPanelActions,
  ZSkeleton,
  ZTable,
  ZTableContainer,
  ZToast,
} from 'zenit-ui';
import { formatBytes } from '../../core/format';
import { APP_SETTINGS } from '../../core/settings/app-settings';
import { toImageRows, validImageRef, type ImageRow } from './container-rows';
import { ContainersApi } from './containers-api';
import { containersError } from './containers-errors';
import { CONTAINERS_SETTINGS } from './containers-settings';
import { PruneImagesDialog, type PruneChoice } from './prune-images-dialog';
import { TEXTE } from '../../i18n/texte';

/**
 * Images of a server: table (tags, id, size, created, number of
 * containers), for operators pull (reference validated like the panel
 * does), remove (confirmed) and prune (dangling only or
 * all unused).
 */
@Component({
  selector: 'app-container-images',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    ZAlert,
    ZAlertAction,
    ZBadge,
    ZButton,
    ZEmptyState,
    ZField,
    ZIcon,
    ZInput,
    ZNum,
    ZPanel,
    ZPanelActions,
    ZSkeleton,
    ZTable,
    ZTableContainer,
  ],
  template: `
    <div class="z-stack">
      @if (canWrite()) {
        <form class="ct-pull" novalidate (submit)="pull($event)">
          <z-field
            [label]="T.referenz"
            for="ct-pull-ref"
            [hint]="T.referenzHinweis"
            [error]="refError()"
          >
            <input
              zInput
              mono
              id="ct-pull-ref"
              autocomplete="off"
              spellcheck="false"
              placeholder="docker.io/library/nginx:1.27"
              [value]="reference()"
              (input)="reference.set($any($event.target).value)"
            />
          </z-field>
          <button zBtn="primary" type="submit" [loading]="pulling()" [disabled]="!refValid()">
            <z-icon name="download" />{{ T.ziehen }}
          </button>
        </form>
        @if (pullOutput()) {
          <pre
            class="mono-sm ct-pull__output"
            role="region"
            tabindex="0"
            [attr.aria-label]="T.ausgabe"
            >{{ pullOutput() }}</pre>
        }
      }
      @if (images.error(); as err) {
        <z-alert status="danger" icon="error" [title]="T.ladeFehler">
          {{ errorText(err) }}
          <button zAlertAction zBtn="secondary" size="sm" type="button" (click)="images.reload()">
            {{ TC.erneutLaden }}
          </button>
        </z-alert>
      }
      <z-panel [title]="T.tabelle" headingLevel="3" flush [busy]="images.isLoading()">
        @if (canWrite()) {
          <button
            zPanelActions
            zBtn="secondary"
            size="sm"
            type="button"
            [loading]="pruning()"
            (click)="prune()"
          >
            <z-icon name="cleaning_services" />{{ T.aufraeumen }}
          </button>
        }
        <button
          zPanelActions
          zBtn="ghost"
          iconOnly
          size="sm"
          type="button"
          [attr.aria-label]="TC.aktualisieren"
          (click)="images.reload()"
        >
          <z-icon name="refresh" />
        </button>
        @if (!images.hasValue() && images.isLoading()) {
          <div class="z-stack"><z-skeleton width="70%" /><z-skeleton width="50%" /></div>
        } @else if (rows().length === 0 && images.hasValue()) {
          <z-empty-state [title]="T.tabelle">{{ T.leer }}</z-empty-state>
        } @else if (rows().length > 0) {
          <z-table-container [ariaLabel]="T.tabelleRegion">
            <table zTable>
              <thead>
                <tr>
                  <th>{{ T.spalten.tags }}</th>
                  <th>{{ T.spalten.id }}</th>
                  <th zNum>{{ T.spalten.groesse }}</th>
                  <th>{{ T.spalten.erstellt }}</th>
                  <th zNum>{{ T.spalten.container }}</th>
                  @if (canWrite()) {
                    <th>
                      <span class="z-visually-hidden">{{ T.spalten.aktionen }}</span>
                    </th>
                  }
                </tr>
              </thead>
              <tbody>
                @for (row of rows(); track row.id) {
                  <tr>
                    <td class="z-mono">
                      @for (tag of row.tags; track tag) {
                        <div>{{ tag }}</div>
                      }
                    </td>
                    <td class="z-mono">{{ row.shortId }}</td>
                    <td zNum>{{ row.size }}</td>
                    <td>{{ row.created }}</td>
                    <td zNum>
                      {{ row.containers }}
                      @if (row.unused) {
                        <z-badge>{{ T.unbenutzt }}</z-badge>
                      }
                    </td>
                    @if (canWrite()) {
                      <td>
                        <button
                          zBtn="ghost"
                          iconOnly
                          size="sm"
                          type="button"
                          [attr.aria-label]="T.entfernen(row.label)"
                          [loading]="busy() === row.id"
                          (click)="remove(row)"
                        >
                          <z-icon name="delete" />
                        </button>
                      </td>
                    }
                  </tr>
                }
              </tbody>
            </table>
          </z-table-container>
        }
      </z-panel>
    </div>
  `,
  styles: `
    .ct-pull {
      display: flex;
      flex-wrap: wrap;
      align-items: end;
      gap: var(--space-3);
    }
    .ct-pull z-field {
      flex: 1 1 calc(var(--space-9) * 5);
    }
    .ct-pull__output {
      max-block-size: calc(var(--space-9) * 4);
      overflow-y: auto;
      white-space: pre-wrap;
      overflow-wrap: anywhere;
    }
  `,
})
export class ContainerImages {
  readonly serverId = input.required<string>();
  /** Operator or admin: pull, remove, prune. */
  readonly canWrite = input(false);

  private readonly api = inject(ContainersApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly locale = inject(APP_SETTINGS).locale;
  private readonly patterns = inject(CONTAINERS_SETTINGS).patterns;
  private readonly refPattern = new RegExp(this.patterns.imageRef);

  protected readonly T = TEXTE.container.images;
  protected readonly TC = TEXTE.container;

  protected readonly reference = signal('');
  protected readonly pulling = signal(false);
  protected readonly pruning = signal(false);
  protected readonly pullOutput = signal('');
  protected readonly busy = signal<string | undefined>(undefined);

  protected readonly images = resource({
    params: () => ({ serverId: this.serverId() }),
    loader: ({ params, abortSignal }) => this.api.listImages(params.serverId, abortSignal),
  });
  protected readonly rows = computed(() =>
    this.images.hasValue() ? toImageRows(this.images.value(), new Date(), this.locale) : [],
  );

  protected readonly refValid = computed(() =>
    validImageRef(this.reference().trim(), this.refPattern, this.patterns.imageRefMaxLength),
  );
  protected readonly refError = computed(() => {
    const ref = this.reference().trim();
    if (ref === '' || this.refValid()) {
      return '';
    }
    return ref.length > this.patterns.imageRefMaxLength
      ? this.T.referenzZuLang(this.patterns.imageRefMaxLength)
      : this.T.referenzUngueltig;
  });

  protected errorText(err: unknown): string {
    return containersError(err).message;
  }

  async pull(event?: Event): Promise<void> {
    event?.preventDefault();
    const ref = this.reference().trim();
    if (!this.refValid() || this.pulling()) {
      return;
    }
    this.pulling.set(true);
    this.pullOutput.set('');
    try {
      const res = await this.api.pullImage(this.serverId(), ref);
      this.pullOutput.set(res.output);
      this.toast.success(this.T.gezogen(ref));
      this.reference.set('');
      this.images.reload();
    } catch (err) {
      const v = containersError(err);
      this.toast.error(v.detail ? `${v.message} (${v.detail})` : v.message, {
        title: this.T.ziehenFehler(ref),
      });
    } finally {
      this.pulling.set(false);
    }
  }

  async remove(row: ImageRow): Promise<void> {
    const ok = await firstValueFrom(
      this.dialog.confirm({
        title: this.T.entfernenTitel(row.label),
        body: this.T.entfernenText,
        confirmLabel: this.T.entfernenKnopf,
        cancelLabel: this.T.abbrechen,
        danger: true,
      }),
      { defaultValue: false },
    );
    if (!ok) {
      return;
    }
    this.busy.set(row.id);
    try {
      await this.api.removeImage(this.serverId(), row.id, false);
      this.toast.success(this.T.entfernt(row.label));
      this.images.reload();
    } catch (err) {
      const v = containersError(err);
      this.toast.error(v.detail ? `${v.message} (${v.detail})` : v.message, {
        title: this.T.entfernenFehler(row.label),
      });
    } finally {
      this.busy.set(undefined);
    }
  }

  async prune(): Promise<void> {
    const ref = this.dialog.open<PruneChoice>(PruneImagesDialog);
    const choice = await firstValueFrom(ref.closed, { defaultValue: undefined });
    if (!choice) {
      return;
    }
    this.pruning.set(true);
    try {
      const res = await this.api.pruneImages(this.serverId(), choice.all);
      this.toast.success(
        this.T.aufgeraeumt(res.deleted.length, formatBytes(res.reclaimedBytes, this.locale)),
      );
      this.images.reload();
    } catch (err) {
      this.toast.error(containersError(err).message, { title: this.T.aufraeumenFehler });
    } finally {
      this.pruning.set(false);
    }
  }
}
