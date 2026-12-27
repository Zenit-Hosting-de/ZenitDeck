import { TestBed } from '@angular/core/testing';
import { settle, typeInto } from '../clusters/spec-helpers';
import { DEFAULT_K8S_EXPLORER_SETTINGS } from './k8s-explorer-settings';
import { ResourceNavigator } from './resource-navigator';
import { apiResource } from './testing';
import { categorize, toResourceTypes } from './resource-types';
import { TEXTE } from '../../i18n/texte';

const T = TEXTE.k8sExplorer;

function makeCategories() {
  const types = toResourceTypes(
    [
      apiResource(),
      apiResource({
        group: 'apps',
        resource: 'deployments',
        kind: 'Deployment',
        subresources: ['scale', 'status'],
      }),
      apiResource({
        group: 'cert-manager.io',
        resource: 'certificates',
        kind: 'Certificate',
        shortNames: ['cert'],
      }),
      apiResource({
        group: 'monitoring.coreos.com',
        resource: 'servicemonitors',
        kind: 'ServiceMonitor',
      }),
    ],
    DEFAULT_K8S_EXPLORER_SETTINGS,
  );
  return categorize(types, DEFAULT_K8S_EXPLORER_SETTINGS);
}

describe('ResourceNavigator', () => {
  afterEach(() => TestBed.resetTestingModule());

  function setup(selected = '/pods') {
    TestBed.configureTestingModule({});
    const fixture = TestBed.createComponent(ResourceNavigator);
    fixture.componentRef.setInput('categories', makeCategories());
    fixture.componentRef.setInput('selected', selected);
    const picked: string[] = [];
    fixture.componentInstance.picked.subscribe((k) => picked.push(k));
    fixture.detectChanges();
    return { fixture, el: fixture.nativeElement as HTMLElement, picked };
  }

  it('renders builtin and custom headings once and sets aria-current and title', () => {
    const { el } = setup('/pods');
    const headings = [...el.querySelectorAll('h3')].map((h) => h.textContent?.trim());
    expect(headings).toEqual([T.kategorien['workloads'], T.kategorien['custom']]);

    const subHeadings = [...el.querySelectorAll('.mono-sm')].map((s) => s.textContent?.trim());
    expect(subHeadings).toEqual(['cert-manager.io', 'monitoring.coreos.com']);

    const items = [...el.querySelectorAll<HTMLButtonElement>('[data-testid="k8s-nav-item"]')];
    expect(items).toHaveLength(4);
    const active = items.filter((b) => b.getAttribute('aria-current') === 'true');
    expect(active).toHaveLength(1);
    expect(active[0].textContent?.trim()).toBe('Pod');
    expect(active[0].getAttribute('title')).toBe('pods');
    expect(active[0].classList.contains('k8s-nav__item--active')).toBe(true);

    const deploy = items.find((b) => b.textContent?.trim() === 'Deployment')!;
    expect(deploy.getAttribute('title')).toBe('deployments.apps');
  });

  it('emits picked type key when an item is clicked', () => {
    const { el, picked } = setup();
    const certBtn = [...el.querySelectorAll<HTMLButtonElement>('[data-testid="k8s-nav-item"]')].find(
      (b) => b.textContent?.trim() === 'Certificate',
    )!;
    certBtn.click();
    expect(picked).toEqual(['cert-manager.io/certificates']);
  });

  it('filters by query and shows an empty message when nothing matches', async () => {
    const { fixture, el } = setup();
    const input = el.querySelector<HTMLInputElement>('input[type="search"]')!;

    typeInto(input, 'cert');
    await settle(fixture, 2);
    expect(
      [...el.querySelectorAll('[data-testid="k8s-nav-item"]')].map((b) => b.textContent?.trim()),
    ).toEqual(['Certificate']);

    typeInto(input, 'does-not-exist');
    await settle(fixture, 2);
    expect(el.querySelectorAll('[data-testid="k8s-nav-item"]')).toHaveLength(0);
    expect(el.textContent).toContain(T.navigator.keinTreffer);

    typeInto(input, '');
    await settle(fixture, 2);
    expect(el.querySelectorAll('[data-testid="k8s-nav-item"]')).toHaveLength(4);
  });
});
