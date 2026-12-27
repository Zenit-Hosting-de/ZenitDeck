import { DIALOG_DATA, DialogRef } from '@angular/cdk/dialog';
import { ChangeDetectionStrategy, Component, inject, signal } from '@angular/core';
import { FormField, form, schema, submit, validate } from '@angular/forms/signals';
import { ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput } from 'zenit-ui';
import { fieldError } from '../../shared/forms';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { ClusterPluginsApi, type PluginActionResult } from './cluster-plugins-api';
import { actionError, type ActionErrorView } from './plugin-model';
import { TEXTE } from '../../i18n/texte';

/** What the Redis failover dialog needs. */
export interface RedisFailoverData {
  readonly clusterId: string;
  /** Name of the logical cluster; typed as confirmation. */
  readonly clusterName: string;
  /** Sentinel master name. */
  readonly masterName: string;
}

export interface RedisFailoverModel {
  confirmName: string;
}

/**
 * Forces a Sentinel failover of one master (SENTINEL FAILOVER). The cluster
 * name has to be typed; the panel checks it again. Closes with the
 * {@link PluginActionResult}.
 */
@Component({
  selector: 'app-redis-failover-dialog',
  changeDetection: ChangeDetectionStrategy.OnPush,
  imports: [FormField, ZAlert, ZButton, ZDialogActions, ZDialogLayout, ZField, ZInput],
  template: `
    <z-dialog [title]="D.titel(data.masterName)">
      <form id="redis-failover-form" class="z-stack" novalidate (submit)="run($event)">
        @if (error(); as e) {
          <z-alert status="danger" icon="error" [title]="D.fehlerTitel" data-testid="redis-error">
            {{ e.message }}
            @if (e.detail) {
              <div class="mono-sm">{{ e.detail }}</div>
            }
          </z-alert>
        }
        <p class="body-sm">{{ D.text }}</p>
        <z-field
          [label]="D.name"
          for="redis-confirm"
          [hint]="D.nameHinweis(data.clusterName)"
          [error]="fieldError(failoverForm.confirmName())"
        >
          <input
            zInput
            mono
            id="redis-confirm"
            autocomplete="off"
            spellcheck="false"
            [placeholder]="data.clusterName"
            [formField]="failoverForm.confirmName"
          />
        </z-field>
      </form>
      <ng-container zDialogActions>
        <button zBtn="ghost" type="button" (click)="ref.close()">{{ T.abbrechen }}</button>
        <button
          zBtn="danger"
          type="submit"
          form="redis-failover-form"
          data-testid="redis-confirm-button"
          [loading]="busy()"
        >
          {{ D.bestaetigen }}
        </button>
      </ng-container>
    </z-dialog>
  `,
})
export class RedisFailoverDialog {
  protected readonly ref = inject<DialogRef<PluginActionResult>>(DialogRef);
  protected readonly data = inject<RedisFailoverData>(DIALOG_DATA);
  private readonly api = inject(ClusterPluginsApi);
  private readonly stepUp = inject(StepUp);

  protected readonly T = TEXTE.clusterPlugins;
  protected readonly D = TEXTE.clusterPlugins.redis.dialog;
  protected readonly fieldError = fieldError;
  protected readonly busy = signal(false);
  protected readonly error = signal<ActionErrorView | undefined>(undefined);
  protected readonly model = signal<RedisFailoverModel>({ confirmName: '' });
  protected readonly failoverForm = form(
    this.model,
    schema<RedisFailoverModel>((p) => {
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
    void submit(this.failoverForm, async () => {
      if (this.busy()) {
        return;
      }
      this.busy.set(true);
      this.error.set(undefined);
      try {
        const res = await this.stepUp.run(() =>
          this.api.redisFailover(this.data.clusterId, this.data.masterName, this.model().confirmName.trim()),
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
