/** Lines added and removed, in the diff's colors; nothing for none. */
export function LineCounts({ added, removed }: { added: number | undefined; removed: number | undefined }) {
  return (
    <>
      {!!added && <span className="text-[var(--add-text)]"> +{added}</span>}
      {!!removed && <span className="text-[var(--del-text)]"> -{removed}</span>}
    </>
  );
}
