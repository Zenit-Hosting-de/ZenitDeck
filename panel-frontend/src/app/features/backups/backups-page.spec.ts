import { Component } from '@angular/core';
import { TestBed } from '@angular/core/testing';
import { provideRouter, Router } from '@angular/router';
import { settle } from '../clusters/spec-helpers';
import { TEXTE } from '../../i18n/texte';
import { BackupsPage } from './backups-page';

@Component({ template: '<p>child</p>' })
class DummyChild {}

describe('BackupsPage', () => {
  afterEach(() => TestBed.resetTestingModule());

  async function setup(initialUrl: string) {
    TestBed.configureTestingModule({
      providers: [
        provideRouter([
          {
            path: 'backups',
            component: BackupsPage,
            children: [
              { path: '', component: DummyChild },
              { path: 'jobs/:id', component: DummyChild },
              { path: 'ziele', component: DummyChild },
              { path: 'verlauf', component: DummyChild },
            ],
          },
        ]),
      ],
    });
    const router = TestBed.inject(Router);
    await router.navigateByUrl(initialUrl);
    const fixture = TestBed.createComponent(BackupsPage);
    await settle(fixture);
    return { fixture, router, el: fixture.nativeElement as HTMLElement };
  }

  function activeTabText(el: HTMLElement): string | undefined {
    return el.querySelector('a[zTab][aria-current="page"], a[zTab].active')?.textContent?.trim();
  }

  it('activates the matching tab across navigation and ignores query params', async () => {
    const { fixture, router, el } = await setup('/backups');
    expect(activeTabText(el)).toBe(TEXTE.backups.tabs.jobs);

    await router.navigateByUrl('/backups/ziele?sort=name');
    await settle(fixture);
    expect(activeTabText(el)).toBe(TEXTE.backups.tabs.ziele);

    await router.navigateByUrl('/backups/verlauf?art=backup');
    await settle(fixture);
    expect(activeTabText(el)).toBe(TEXTE.backups.tabs.verlauf);

    await router.navigateByUrl('/backups/jobs/job-1');
    await settle(fixture);
    expect(activeTabText(el)).toBe(TEXTE.backups.tabs.jobs);
  });
});
