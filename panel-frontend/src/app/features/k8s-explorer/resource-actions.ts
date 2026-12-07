import { Injectable, inject } from '@angular/core';
import { firstValueFrom } from 'rxjs';
import { ZDialog, ZToast } from 'zenit-ui';
import { StepUp, StepUpCanceledError } from '../../shared/step-up/step-up';
import { explorerErrorText } from './explorer-errors';
import { K8sExplorerApi, type ObjectRef } from './k8s-explorer-api';
import { ScaleDialog, type ScaleDialogData } from './scale-dialog';
import { isNamespace, type ResourceType } from './resource-types';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

/** An object plus the type it belongs to. */
export interface ActionTarget {
  readonly clusterId: string;
  readonly type: ResourceType;
  readonly namespace: string;
  readonly name: string;
}

function ref(t: ActionTarget): ObjectRef {
  return { gvr: t.type.gvr, namespace: t.namespace, name: t.name };
}

/**
 * The object actions shared by the table and the detail view: scale
 * (dialog), restart (confirmation), delete (confirmation; cluster-scoped
 * objects need the typed name, namespaces also a fresh second factor via
 * StepUp). Every result is reported as a toast; each method resolves with
 * true when the action ran.
 */
@Injectable({ providedIn: 'root' })
export class ResourceActions {
  private readonly api = inject(K8sExplorerApi);
  private readonly dialog = inject(ZDialog);
  private readonly toast = inject(ZToast);
  private readonly stepUp = inject(StepUp);

  async scale(target: ActionTarget, current: number | undefined): Promise<boolean> {
    const ref$ = this.dialog.open<number, ScaleDialogData>(ScaleDialog, {
      data: { name: target.name, current },
    });
    const replicas = await firstValueFrom(ref$.closed, { defaultValue: undefined });
    if (replicas === undefined) {
      return false;
    }
    try {
      const n = await this.api.scale(target.clusterId, ref(target), replicas);
      this.toast.success(T.aktionen.skaliert(target.name, n));
      return true;
    } catch (err) {
      this.toast.error(explorerErrorText(err), { title: T.aktionen.skalierenFehler });
      return false;
    }
  }

  async restart(target: ActionTarget): Promise<boolean> {
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: T.aktionen.neustartTitel(target.name),
        body: T.aktionen.neustartText,
        confirmLabel: T.aktionen.neustartBestaetigen,
        cancelLabel: T.abbrechen,
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return false;
    }
    try {
      await this.api.restart(target.clusterId, ref(target));
      this.toast.success(T.aktionen.neugestartet(target.name));
      return true;
    } catch (err) {
      this.toast.error(explorerErrorText(err), { title: T.aktionen.neustartFehler });
      return false;
    }
  }

  async delete(target: ActionTarget): Promise<boolean> {
    const clusterScoped = !target.type.namespaced;
    const body = isNamespace(target.type)
      ? T.aktionen.loeschenTextNamespace
      : clusterScoped
        ? T.aktionen.loeschenTextClusterweit
        : T.aktionen.loeschenText;
    const confirmed = await firstValueFrom(
      this.dialog.confirm({
        title: T.aktionen.loeschenTitel(target.type.label, target.name),
        body,
        confirmLabel: T.aktionen.loeschenBestaetigen,
        cancelLabel: T.abbrechen,
        danger: true,
        ...(clusterScoped
          ? { requireText: target.name, requireLabel: T.aktionen.loeschenEingabe(target.name) }
          : {}),
      }),
      { defaultValue: false },
    );
    if (!confirmed) {
      return false;
    }
    try {
      await this.stepUp.run(() =>
        this.api.delete(target.clusterId, ref(target), clusterScoped ? target.name : ''),
      );
      this.toast.success(T.aktionen.geloescht(target.name));
      return true;
    } catch (err) {
      if (!(err instanceof StepUpCanceledError)) {
        this.toast.error(explorerErrorText(err), { title: T.aktionen.loeschenFehler });
      }
      return false;
    }
  }
}
