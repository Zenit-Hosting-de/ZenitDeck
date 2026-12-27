import { AlertList } from './alert-list';
import { AlertsPage } from './alerts-page';
import { ALERTS_ROUTES } from './alerts.routes';
import { ChannelsList } from './channels-list';
import { RulesList } from './rules-list';
import { TEXTE } from '../../i18n/texte';

describe('ALERTS_ROUTES', () => {
  it('mounts AlertsPage with Alarme, Regeln, Kanäle children and wildcard redirect', async () => {
    expect(ALERTS_ROUTES).toHaveLength(1);
    const root = ALERTS_ROUTES[0];
    expect(root?.path).toBe('');
    expect(await root?.loadComponent?.()).toBe(AlertsPage);

    const children = root?.children ?? [];
    expect(children).toHaveLength(4);

    const [index, rules, channels, wildcard] = children;
    expect(index?.path).toBe('');
    expect(index?.pathMatch).toBe('full');
    expect(index?.title).toBe(
      `${TEXTE.alarme.tabs.alarme} · ${TEXTE.alarme.titel} · ${TEXTE.app.name}`,
    );
    expect(await index?.loadComponent?.()).toBe(AlertList);

    expect(rules?.path).toBe('regeln');
    expect(rules?.title).toBe(
      `${TEXTE.alarme.tabs.regeln} · ${TEXTE.alarme.titel} · ${TEXTE.app.name}`,
    );
    expect(await rules?.loadComponent?.()).toBe(RulesList);

    expect(channels?.path).toBe('kanaele');
    expect(channels?.title).toBe(
      `${TEXTE.alarme.tabs.kanaele} · ${TEXTE.alarme.titel} · ${TEXTE.app.name}`,
    );
    expect(await channels?.loadComponent?.()).toBe(ChannelsList);

    expect(wildcard?.path).toBe('**');
    expect(wildcard?.redirectTo).toBe('');
  });
});
