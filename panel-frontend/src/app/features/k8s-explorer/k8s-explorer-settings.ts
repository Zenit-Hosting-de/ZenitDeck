import { InjectionToken } from '@angular/core';
import defaults from './k8s-explorer-settings.json';

/** One navigator group with its well-known resources ("group/resource", "" group = core). */
export interface ExplorerCategory {
  /** Key of the group heading in `TEXTE.k8sExplorer.kategorien`. */
  readonly id: string;
  /** Resources in display order, written as "group/resource" ("/pods", "apps/deployments"). */
  readonly resources: readonly string[];
}

/** Reconnect and refresh of the live table. */
export interface ExplorerWatchSettings {
  /** First reconnect delay after the WatchResources stream broke. */
  readonly backoffInitialMs: number;
  readonly backoffMaxMs: number;
  /**
   * Watch events carry objects, not table cells: after an event the list is
   * fetched again (cells from the server table) at most this often.
   */
  readonly relistDebounceMs: number;
  /** Polling interval for resources that cannot be watched (Secrets). */
  readonly pollIntervalMs: number;
}

/** Pod log viewer. */
export interface ExplorerLogSettings {
  /** Preselected number of lines from the end. */
  readonly tailLines: number;
  readonly tailOptions: readonly number[];
  /** Lines kept in the browser; older ones are dropped. */
  readonly maxLines: number;
  /** Delay before a followed stream that ended is opened again. */
  readonly reconnectMs: number;
}

/** Exec into a pod (terminal). */
export interface ExplorerExecSettings {
  /** Command preselected in the form (split at spaces into an argument array). */
  readonly defaultCommand: string;
  readonly commandOptions: readonly string[];
  /** Every argument must match (no shell, SECURITY.md 4.3). */
  readonly argumentPattern: string;
  readonly maxArguments: number;
}

/**
 * Settings of the Kubernetes resource explorer. The defaults live in
 * `k8s-explorer-settings.json`, so nothing is hard-wired in the components;
 * tests and a later runtime configuration override them through
 * {@link K8S_EXPLORER_SETTINGS}.
 */
export interface K8sExplorerSettings {
  readonly categories: readonly ExplorerCategory[];
  /**
   * API groups that belong to Kubernetes itself. Resources of other groups
   * are listed under "Custom Resources" (grouped by API group).
   */
  readonly builtinGroups: readonly string[];
  /** Group suffixes that also count as built in (".k8s.io"). */
  readonly builtinGroupSuffixes: readonly string[];
  /** Resources the navigator never offers ("group/resource"). */
  readonly hiddenResources: readonly string[];
  /** Resource opened first ("group/resource"). */
  readonly defaultResource: string;
  /** Workloads with "Neu starten" ("group/resource"). */
  readonly restartable: readonly string[];
  /** Resources the panel refuses to watch; the table polls them instead. */
  readonly unwatchable: readonly string[];
  /** Page size of ListResources (0: panel default). */
  readonly listLimit: number;
  readonly watch: ExplorerWatchSettings;
  /** Automatic reload of the detail view in milliseconds; 0 disables it. */
  readonly detailRefreshMs: number;
  /** Upper bound of namespaces offered in the selector. */
  readonly namespaceListLimit: number;
  /** Highest replica count the scale dialog accepts. */
  readonly scaleMax: number;
  /** Upper bound of the YAML sent to ApplyResource, in bytes. */
  readonly maxYamlBytes: number;
  /** Lines of the client-side diff before it is cut. */
  readonly diffMaxLines: number;
  readonly logs: ExplorerLogSettings;
  readonly exec: ExplorerExecSettings;
  /** A revealed Secret value is hidden again after this time; 0 keeps it. */
  readonly secretRevealHideMs: number;
  /** Object names (DNS subdomain). */
  readonly namePattern: string;
  /** Namespace names (DNS label). */
  readonly namespacePattern: string;
  readonly labelSelectorPattern: string;
}

/** The settings shipped with the build. */
export const DEFAULT_K8S_EXPLORER_SETTINGS: K8sExplorerSettings = defaults;

/** Injection token for the active {@link K8sExplorerSettings}. */
export const K8S_EXPLORER_SETTINGS = new InjectionToken<K8sExplorerSettings>(
  'K8S_EXPLORER_SETTINGS',
  { providedIn: 'root', factory: () => DEFAULT_K8S_EXPLORER_SETTINGS },
);
