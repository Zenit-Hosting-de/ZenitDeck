import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FormField, form, schema, submit, validate } from '@angular/forms/signals';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput, ZSelect } from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { ClusterPluginsApi, type PluginActionResult } from './cluster-plugins-api';
import { CLUSTER_PLUGINS_SETTINGS } from './cluster-plugins-settings';
import { actionError, type ActionErrorView } from './plugin-model';
import { TEXTE } from '../../i18n/texte';

/** What the switchover dialog needs. */
export interface PatroniSwitchoverData {
  readonly clusterId: string;
  /** Name of the logical cluster; typed as confirmation. */
  readonly clusterName: string;
  /** Running replicas that can become leader. */
  readonly candidates: readonly string[];
  /** The cluster has a leader (else only a failover is possible). */
  readonly hasLeader: boolean;
}

/** Form model of the switchover dialog. */
export interface PatroniSwitchoverModel {
  kind: 'switchover' | 'failover';
  /** Empty: Patroni picks (switchover only). */
  candidate: string;
  confirmName: string;
}

/**
 * Patroni switchover (planned, needs a leader, candidate optional) or
 * manual failover (candidate required). The cluster name has to be typed
 * (the panel checks `confirm_name` again). Closes with the
 * {@link PluginActionResult}.
 */
@Component({
  selector: 'app-patroni-switchover-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput, ZSelect],
  template: `
    <z-dialog [title]="title()">
      <form id="patroni-switchover-form" class="z-stack" novalidate (submit)="run($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="D.fehlerTitel" data-testid="patroni-error">
            {{ e.message }}
            @if (e.detail) {
              <div class="mono-sm">{{ e.detail }}</div>
            }
          </z-alert>
        }
        <p class="body-sm">{{ failover() ? D.textFailover : D.textSwitchover }}</p>
        <z-field [label]="D.art" for="patroni-kind">
          <z-select>
            <select id="patroni-kind" [formField]="switchForm.kind">
              @if (data.hasLeader) {
                <option value="switchover">{{ D.artSwitchover }}</option>
              }
              <option value="failover">{{ D.artFailover }}</option>
            </select>
          </z-select>
        </z-field>
        <z-field
          [label]="D.kandidat"
          for="patroni-candidate"
          [hint]="D.kandidatHinweis"
          [error]="fieldError(switchForm.candidate())"
        >
          <z-select>
            <select id="patroni-candidate" [formField]="switchForm.candidate">
              @if (!failover()) {
                <option value="">{{ D.kandidatAuto }}</option>
              } @else {
                <option value="" disabled>–</option>
              }
              @for (c of candidates; track c) {
                <option [value]="c">{{ c }}</option>
              }
            </select>
          </z-select>
        </z-field>
        <z-field
          [label]="D.name"
          for="patroni-confirm"
          [hint]="D.nameHinweis(data.clusterName)"
          [error]="fieldError(switchForm.confirmName())"
        >
          <input
            zInput
            mono
            id="patroni-confirm"
            autocomplete="off"
            spellcheck="false"
            [placeholder]="data.clusterName"
            [formField]="switchForm.confirmName"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          zBtn="danger"
          type="submit"
          form="patroni-switchover-form"
          data-testid="patroni-confirm-button"
          [loading]="busy()"
        >
          {{ D.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class PatroniSwitchoverDialog {
  protected readonly ref = inject<DialogRef<PluginActionResult>>(DialogRef);
  protected readonly data = inject<PatroniSwitchoverData>(DIALOG_DATA);
  private readonly api = inject(ClusterPluginsApi);
  private readonly stepUp = inject(StepUp);
  private readonly namePattern = new RegExp(inject(CLUSTER_PLUGINS_SETTINGS).patroniMemberPattern);

  protected readonly T = TEXTE.clusterPlugins;
  protected readonly D = TEXTE.clusterPlugins.patroni.dialog;
  protected readonly fieldError = fieldError;
  /** Only names the panel would accept are offered. */
  protected readonly candidates = this.data.candidates.filter((c) => this.namePattern.test(c));

  protected readonly busy = signal(false);
  protected readonly error = signal<ActionErrorView | undefined>(undefined);
  protected readonly model = signal<PatroniSwitchoverModel>({
    kind: this.data.hasLeader ? 'switchover' : 'failover',
    candidate: '',
    confirmName: '',
  });
  protected readonly failover = computed(() => this.model().kind === 'failover');
  protected readonly title = computed(() =>
    this.failover() ? this.D.titelFailover(this.data.clusterName) : this.D.titelSwitchover(this.data.clusterName),
  );

  protected readonly switchForm = form(
    this.model,
    schema<PatroniSwitchoverModel>((p) => {
      validate(p.candidate, ({ value, valueOf }) => {
        const v = value();
        if (v === '') {
          return valueOf(p.kind) === 'failover' ? { kind: 'required', message: this.D.kandidatFehlt } : undefined;
        }
        return this.candidates.includes(v) ? undefined : { kind: 'candidate', message: this.D.kandidatFehlt };
      });
      validate(p.confirmName, ({ value }) => {
        const v = value().trim();
        if (v === '') {
          return { kind: 'required', message: this.D.nameFehlt };
        }
        return v === this.data.clusterName ? undefined : { kind: 'confirmName', message: this.D.nameFalsch };
      });
    }),
  );

  protected run(event: Event): void {
    event.preventDefault();
    if (this.busy()) {
      return;
    }
    void submit(this.switchForm, async () => {
      if (this.busy()) {
        return;
      }
      this.busy.set(true);
      this.error.set(undefined);
      const m = this.model();
      try {
        const res = await this.stepUp.run(() =>
          this.api.patroniSwitchover(this.data.clusterId, m.candidate, m.kind === 'failover', m.confirmName.trim()),
        );
        this.ref.close(res);
      } catch (err) {
        if (!(err instanceof StepUpCanceledError)) {
          this.error.set(actionError(err));
        }
      } finally {
        this.busy.set(false);
      }
    });
  }
}
