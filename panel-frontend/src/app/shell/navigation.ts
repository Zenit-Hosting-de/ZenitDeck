import { TEXTE } from '../i18n/texte';

/** One area of the main navigation. */
export interface NavArea {
  /** Route path below the shell. */
  readonly path: string;
  /** Link text; equals the page title. */
  readonly label: string;
  /** True for areas that are announced but not built yet. */
  readonly planned: boolean;
}

/** The areas of ZenitDeck in navigation order. */
export const NAV_AREAS: readonly NavArea[] = [
  { path: 'servers', label: TEXTE.navigation.server, planned: false },
  { path: 'updates', label: TEXTE.navigation.updates, planned: false },
  { path: 'clusters', label: TEXTE.navigation.cluster, planned: false },
  { path: 'rollouts', label: TEXTE.navigation.rollouts, planned: false },
  { path: 'playbooks', label: TEXTE.navigation.playbooks, planned: false },
  { path: 'compose', label: TEXTE.navigation.compose, planned: false },
  { path: 'gameservers', label: TEXTE.navigation.gameserver, planned: false },
  { path: 'backups', label: TEXTE.navigation.backups, planned: false },
  { path: 'ssh-keys', label: TEXTE.navigation.sshKeys, planned: false },
  { path: 'firewall-templates', label: TEXTE.navigation.firewallVorlagen, planned: false },
  { path: 'kubernetes', label: TEXTE.navigation.kubernetes, planned: false },
  { path: 'helm', label: TEXTE.navigation.helm, planned: false },
  { path: 'alerts', label: TEXTE.navigation.alarme, planned: false },
  { path: 'api-tokens', label: TEXTE.navigation.apiTokens, planned: false },
  { path: 'audit', label: TEXTE.navigation.audit, planned: false },
];
