/** The first paragraph of a description: what lists show of it (D14); the whole text where it is read. */
export function firstParagraph(text: string | undefined): string {
  return (text ?? "").trim().split(/\n\s*\n/)[0] ?? "";
}
