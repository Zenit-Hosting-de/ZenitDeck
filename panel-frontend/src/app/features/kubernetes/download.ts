/**
 * Offers `text` as a file download through a temporary object URL. The
 * anchor never enters the document; the URL is revoked once the browser had
 * the chance to start the download.
 */
export function downloadText(fileName: string, text: string, type = 'application/yaml'): void {
  const url = URL.createObjectURL(new Blob([text], { type }));
  const a = document.createElement('a');
  a.href = url;
  a.download = fileName;
  a.rel = 'noopener';
  a.click();
  setTimeout(() => URL.revokeObjectURL(url), 60_000);
}
