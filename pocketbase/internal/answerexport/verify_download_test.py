"""Round-trip assertions for TestFullDownload's synthetic HTTP response."""

import csv
from io import TextIOWrapper
from pathlib import Path
import sys
import zipfile

import pyreadstat
import pandas as pd

with zipfile.ZipFile(sys.argv[1]) as archive:
    datasets = {}
    manifest = list(csv.DictReader(TextIOWrapper(archive.open("manifest.csv"))))
    for row in manifest:
        name = row["sav_file"]
        archive.extract(name, Path(sys.argv[1]).parent)
        data, meta = pyreadstat.read_sav(str(Path(sys.argv[1]).parent / name))
        assert len(data) == int(row["rows"])
        datasets[Path(name).stem] = (data, meta)
    registry, _ = datasets["participants"]
    assert set(registry.study_code) == {"001", "002"}
    daily, meta = datasets["daily"]
    codes = dict(zip(registry.participant_id, registry.study_code))
    for row in manifest:
        if row["source_csv"] == "participants.csv":
            continue
        data, _ = datasets[Path(row["sav_file"]).stem]
        assert len(data) == 1 and data.study_code.tolist() == ["001"]
        for filename in [row["source_csv"], row["source_csv"].removesuffix("_ids.csv") + "_names.csv"]:
            with TextIOWrapper(archive.open(filename), encoding="utf-8", newline="") as stream:
                reader = csv.DictReader(stream)
                assert reader.fieldnames[:3] == ["id", "user", "code"]
                records = list(reader)
                assert len(records) == 1
                assert records[0]["code"] == codes[records[0]["user"]] == "001"
    assert b"excluded_only_key" not in archive.read("question_lookup.csv")
    assert daily.comment[0] == "Rad ett\nÅäö"
    assert daily.dilator_length_cm[0] == 10 and daily.dilator_use[0] == 1
    assert str(daily.report_date[0]) == "2026-03-29"
    assert pd.isna(daily.pain_during_use[0])
    assert meta.variable_value_labels["dilator_use"] == {0: "Nej", 1: "Ja"}
    assert "gammal" in daily.iloc[0].values
    book = list(
        csv.DictReader(TextIOWrapper(archive.open("codebook.csv"), encoding="utf-8"))
    )
    baseline, meta = datasets["baseline"]
    for row in book:
        if row["dataset"] != "baseline":
            continue
        name = row["variable"]
        if row["option"].endswith("barn vaginalt"):
            assert baseline[name][0] == (1 if row["type"] == "indicator" else 0)
        if row["question_key"] == "followup_5u3cydwh92re50o_i235kaza3489msm":
            assert baseline[name][0] == 2
        if row["question_key"] == "w60agvus8oz07k8_fjkqkrffjmulav7_1":
            assert (
                meta.variable_value_labels[name][baseline[name][0]]
                == "Vid upprepade tillfällen"
            )
    assert "Retired choice" in archive.read("conversion_exceptions.csv").decode()
