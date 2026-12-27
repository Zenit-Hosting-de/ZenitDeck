import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, submit, validate } from '@angular/forms/signals';
import {
  ZAlert,
  ZButton,
  ZCheckbox,
  ZDialogActions,
  ZDialogLayout,
  ZField,
  ZInput,
  ZToast,
} from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { JobProgress } from '../updates/job-progress';
import { K8sNodesApi } from './k8s-nodes-api';
import { K8S_NODES_SETTINGS } from './k8s-nodes-settings';
import { nodeError } from './node-errors';
import type { DrainImpact } from './node-view';
import { TEXTE } from '../../i18n/texte';

/** Input of {@link DrainDialog}. */
export interface DrainDialogData {
  readonly clusterId: string;
  readonly nodeName: string;
  /** Pods that would be evicted, when the caller knows them (node detail). */
  readonly impact?: DrainImpact;
}

/** Result of the dialog: the job id once the drain started, else undefined. */
export type DrainDialogResult = string | undefined;

/** Form model of the dialog; numbers are typed as text and checked by the schema. */
export interface DrainModel {
  deleteEmptyDirData: boolean;
  force: boolean;
  gracePeriod: string;
  timeout: string;
  confirm: string;
}

const INTEGER = /^-?\d+$/;

/** Parses an optional integer field: '' gives `fallback`, invalid gives NaN. */
export function parseOptionalInt(text: string, fallback: number): number {
  const v = text.trim();
  if (v === '') {
    return fallback;
  }
  return INTEGER.test(v) ? Number(v) : Number.NaN;
}

/**
 * Dialog "Node leeren": options (delete emptyDir data, force, grace period,
 * timeout), confirmation by typing the node name (checked again by the
 * panel, SECURITY.md 4.6) and, once started, the live progress of the drain
 * job (`app-job-progress`, UpdateService.WatchJob). A fresh second factor is
 * requested through StepUp if the panel asks for it. Closes with the job id.
 */
@Component({
  selector: 'app-k8s-drain-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [
    FormField,
    JobProgress,
    ZAlert,
    ZButton,
    ZCheckbox,
    ZDialogActions,
    ZDialogLayout,
    ZField,
    ZInput,
  ],
  template: `
    <z-dialog [title]="T.titel(data.nodeName)">
      @if (jobId(); as id) {
        <app-job-progress [jobId]="id" [canWrite]="true" (closed)="close()" />
      } @else {
        <form id="k8s-drain-form" class="z-stack" novalidate (submit)="start($event)">
          @if (error(); as e) {
            <z-alert status="danger" icon="error" [title]="T.fehler">
              {{ e.message }}
              @if (e.detail) {
                <span class="mono-sm">{{ e.detail }}</span>
              }
            </z-alert>
          }
          <p class="body-sm">{{ T.text }}</p>
          @if (data.impact; as i) {
            <p class="body-sm z-muted" data-testid="drain-impact">
              {{ T.betroffen(i.pods, i.emptyDir, i.unmanaged) }}
            </p>
          }
          <p class="body-sm z-muted">{{ T.daemonSetsHinweis }}</p>
          <fieldset class="z-stack">
            <legend class="title-sm">{{ T.optionen }}</legend>
            <z-checkbox
              [formField]="drainForm.deleteEmptyDirData"
              ariaDescribedby="drain-emptydir-hint"
            >
              {{ T.emptyDir }}
            </z-checkbox>
            <span id="drain-emptydir-hint" class="caption z-subtle">{{ T.emptyDirHinweis }}</span>
            <z-checkbox [formField]="drainForm.force" ariaDescribedby="drain-force-hint">
              {{ T.erzwingen }}
            </z-checkbox>
            <span id="drain-force-hint" class="caption z-subtle">{{ T.erzwingenHinweis }}</span>
          </fieldset>
          <z-field
            [label]="T.gnadenfrist"
            for="drain-grace"
            [hint]="T.gnadenfristHinweis"
            [error]="fieldError(drainForm.gracePeriod())"
          >
            <input
              zInput
              mono
              id="drain-grace"
              inputmode="numeric"
              autocomplete="off"
              [formField]="drainForm.gracePeriod"
            />
          </z-field>
          <z-field
            [label]="T.zeitlimit"
            for="drain-timeout"
            [hint]="T.zeitlimitHinweis(settings.timeoutMaxSeconds)"
            [error]="fieldError(drainForm.timeout())"
          >
            <input
              zInput
              mono
              id="drain-timeout"
              inputmode="numeric"
              autocomplete="off"
              [formField]="drainForm.timeout"
            />
          </z-field>
          <z-field
            [label]="T.bestaetigen"
            for="drain-confirm"
            [hint]="T.bestaetigenHinweis(data.nodeName)"
            [error]="fieldError(drainForm.confirm())"
          >
            <input
              zInput
              mono
              id="drain-confirm"
              autocomplete="off"
              spellcheck="false"
              [placeholder]="data.nodeName"
              [formField]="drainForm.confirm"
            />
          </z-field>
        </form>
      }
      <ng-container zDialogActions>
        @if (jobId()) {
          <button zBtn="secondary" type="button" (click)="close()">{{ T.fertig }}</button>
        } @else {
          <button zBtn="ghost" type="button" (click)="close()">{{ TN.abbrechen }}</button>
          <button
            zBtn="danger"
            type="submit"
            form="k8s-drain-form"
            [disabled]="!nameMatches()"
            [loading]="busy()"
          >
            {{ T.starten }}
          </button>
        }
      </ng-container>
    </z-dialog>
  `,
})
export class DrainDialog {
  protected readonly data = inject<DrainDialogData>(DIALOG_DATA);
  private readonly ref = inject<DialogRef<DrainDialogResult>>(DialogRef);
  private readonly api = inject(K8sNodesApi);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);
  protected readonly settings = inject(K8S_NODES_SETTINGS).drain;

  protected readonly T = TEXTE.k8sNodes.drainDialog;
  protected readonly TN = TEXTE.k8sNodes;
  protected readonly fieldError = fieldError;

  protected readonly model = signal<DrainModel>({
    deleteEmptyDirData: this.settings.defaultDeleteEmptyDirData,
    force: this.settings.defaultForce,
    gracePeriod: '',
    timeout:
      this.settings.defaultTimeoutSeconds > 0 ? String(this.settings.defaultTimeoutSeconds) : '',
    confirm: '',
  });

  protected readonly drainForm = form(this.model, (p) => {
    const s = this.settings;
    validate(p.gracePeriod, ({ value }) => {
      const n = parseOptionalInt(value(), -1);
      return Number.isInteger(n) && n >= s.gracePeriodMinSeconds && n <= s.gracePeriodMaxSeconds
        ? undefined
        : {
            kind: 'range',
            message: this.T.gnadenfristFormat(s.gracePeriodMinSeconds, s.gracePeriodMaxSeconds),
          };
    });
    validate(p.timeout, ({ value }) => {
      const n = parseOptionalInt(value(), 0);
      return Number.isInteger(n) && n >= s.timeoutMinSeconds && n <= s.timeoutMaxSeconds
        ? undefined
        : {
            kind: 'range',
            message: this.T.zeitlimitFormat(s.timeoutMinSeconds, s.timeoutMaxSeconds),
          };
    });
    validate(p.confirm, ({ value }) =>
      value() === this.data.nodeName
        ? undefined
        : { kind: 'confirm', message: this.T.bestaetigenFalsch },
    );
  });

  protected readonly nameMatches = computed(() => this.model().confirm === this.data.nodeName);
  protected readonly busy = signal(false);
  protected readonly error = signal<{ message: string; detail: string } | undefined>(undefined);
  protected readonly jobId = signal('');

  protected start(event: Event): void {
    event.preventDefault();
    void submit(this.drainForm, async () => {
      const m = this.model();
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const id = await this.stepUp.run(() =>
          this.api.drain(this.data.clusterId, this.data.nodeName, m.confirm, {
            deleteEmptyDirData: m.deleteEmptyDirData,
            force: m.force,
            gracePeriodSeconds: parseOptionalInt(m.gracePeriod, -1),
            timeoutSeconds: parseOptionalInt(m.timeout, 0),
          }),
        );
        this.toast.success(this.T.gestartet(this.data.nodeName));
        this.jobId.set(id);
      } catch (err) {
        if (!(err instanceof StepUpCanceledError)) {
          this.error.set(nodeError(err));
        }
      } finally {
        this.busy.set(false);
      }
    });
  }

  protected close(): void {
    this.ref.close(this.jobId() || undefined);
  }
}
