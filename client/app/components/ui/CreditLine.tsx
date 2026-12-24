import { creditParts } from "../../lib/credits";

/** A credit line with its web addresses linked, as a source's terms ask a credit beside its data to be. */
export function CreditLine({ text }: { text: string }) {
  return (
    <>
      {creditParts(text).map((p, i) =>
        p.href ? (
          <a key={i} href={p.href} rel="noopener">
            {p.text}
          </a>
        ) : (
          p.text
        ),
      )}
    </>
  );
}
