import { downloadText } from './download';

describe('downloadText', () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('creates an object URL with default yaml type, clicks a detached anchor and revokes later', () => {
    vi.useFakeTimers();
    const createUrl = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:test-yaml');
    const revokeUrl = vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);
    const appendSpy = vi.spyOn(document.body, 'appendChild');
    let clicked: { href: string; download: string; rel: string } | undefined;
    const clickSpy = vi
      .spyOn(HTMLAnchorElement.prototype, 'click')
      .mockImplementation(function (this: HTMLAnchorElement) {
        clicked = { href: this.href, download: this.download, rel: this.rel };
      });

    downloadText('prod-kubeconfig.yaml', 'apiVersion: v1\n');

    expect(createUrl).toHaveBeenCalledTimes(1);
    const blob = createUrl.mock.calls[0][0] as Blob;
    expect(blob).toBeInstanceOf(Blob);
    expect(blob.type).toBe('application/yaml');
    expect(blob.size).toBe('apiVersion: v1\n'.length);

    expect(clickSpy).toHaveBeenCalledTimes(1);
    expect(appendSpy).not.toHaveBeenCalled();
    expect(clicked).toEqual({
      href: 'blob:test-yaml',
      download: 'prod-kubeconfig.yaml',
      rel: 'noopener',
    });

    vi.advanceTimersByTime(59_999);
    expect(revokeUrl).not.toHaveBeenCalled();

    vi.advanceTimersByTime(1);
    expect(revokeUrl).toHaveBeenCalledWith('blob:test-yaml');
  });

  it('supports a custom MIME type', () => {
    const createUrl = vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:test-json');
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);
    vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => undefined);

    downloadText('data.json', '{}', 'application/json');

    const blob = createUrl.mock.calls[0][0] as Blob;
    expect(blob.type).toBe('application/json');
  });
});
