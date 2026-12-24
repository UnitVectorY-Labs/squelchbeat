"""Extract public safety trunked base frequencies from an FCC ULS l_LMpriv.zip.

python3 scripts/fcc_sites.py l_LMpriv.zip > sites.csv
Only public license/site identifiers and assignments are exported.
"""
import csv
import sys
import zipfile
from collections import defaultdict
from decimal import Decimal, InvalidOperation

archive = zipfile.ZipFile(sys.argv[1])


def rows(name, fields):
    with archive.open(name + ".dat") as source:
        for line in source:
            row = line.decode("latin1").strip().split("|")
            if len(row) >= fields and row[0] == name:
                yield row


active = {r[1]: r[4] for r in rows("HD", 7)
          if r[5] == "A" and r[6] in {"SY", "YE", "YF", "YP", "YW"}}
sites = {(r[1], r[8]): (r[14], r[13], r[12], active[r[1]], r[8])
         for r in rows("LO", 15)
         if r[1] in active and r[6] == "F" and r[14] and r[5] != "D"}
channels = defaultdict(set)
for r in rows("FR", 11):
    site = sites.get((r[1], r[6]))
    if site and r[8].startswith("FB") and r[5] != "D":
        try:
            hz = int(Decimal(r[10]) * 1000000)
        except (InvalidOperation, ValueError):
            continue
        if 769000000 <= hz < 776000000 or 851000000 <= hz < 862000000:
            channels[site].add(hz)

out = csv.writer(sys.stdout)
for key, values in sorted(channels.items()):
    out.writerow([*key, *sorted(values)])
