"""Append analysis files to a completed legacy ZIP. PocketBase supplies the schema on stdin."""

import csv
import hashlib
import io
import json
import math
import re
import sys
import tempfile
import zipfile
from collections import Counter
from dataclasses import dataclass, field
from datetime import datetime, timezone
from pathlib import Path

import pandas as pd
import pyreadstat

# Preserve long comments in the CSV and exception report even beyond SAV limits.
csv.field_size_limit(sys.maxsize)


@dataclass
class Column:
    name: str
    source: str
    label: str
    kind: str = "string"
    codes: dict = field(default_factory=dict)
    unit: str = ""
    measure: str = "nominal"
    question: str = ""
    option: str = ""
    condition: str = ""
    # Fields derived from a placeholder option share a single source column.
    role: str = ""


RESPONSE = [
    Column("response_id", "id", "Svars-ID"),
    Column("participant_id", "user", "Deltagar-ID"),
    Column("study_code", "code", "Studiekod"),
    Column("started_at", "started", "Formuläret öppnades (UTC)", "datetime"),
    Column("report_date", "date", "Formulärdag", "date"),
    Column("submitted_at", "created", "Inskickat (UTC)", "datetime"),
    Column("updated_at", "updated", "Senast uppdaterat (UTC)", "datetime"),
]
PARTICIPANTS = [
    Column("participant_id", "id", "Deltagar-ID"),
    Column("study_code", "code", "Studiekod"),
    Column("diagnosis", "diagnosis", "Diagnos"),
    Column("study_group", "type", "Studiegrupp (PRE/POST)"),
    Column("treatment_start", "treatmentStart", "Behandlingsstart", "date"),
    Column("treatment_end", "treatmentEnd", "Behandlingsslut", "date"),
]
YES_NO = {"Nej": 0, "Ja": 1}
EPOCH = datetime(1582, 10, 14)
ORDINAL = {
    "6w7qqbtusy0j1j9",
    "ktmxewvswsgpkh6",
    "mmsgnaah98vpicg",
    "p124eiu3ah1nfil",
    "ui5z16j7b4rl6c5",
    "yjetcsmu00xc2pi",
}


def digest(text):
    return hashlib.sha256(text.encode()).hexdigest()[:12]


def option_codes(q, dictionary):
    # Frozen codes include retired labels. New configured labels get the same
    # fallback code regardless of which other labels exist on a given day.
    known = dictionary["codes"].get(q["OptionSet"], {})
    codes = dict(known)
    for configured in q["Options"] or []:
        label = amount_template(configured)
        if label not in codes:
            codes[label] = YES_NO.get(label, 1000 + int(digest(label), 16))
    if len(set(codes.values())) != len(codes):
        raise ValueError("Duplicate response codes in option set " + q["OptionSet"])
    return codes


def column_name(key, dictionary):
    aliases = dictionary["variables"]
    if key in aliases:
        return aliases[key]
    parts = key.split("_")
    if len(parts) == 3 and parts[0] == "followup" and parts[2] in aliases:
        return (
            dictionary["forms"].get(parts[1], "form_" + digest(parts[1]))
            + "_"
            + aliases[parts[2]]
        )
    if len(parts) > 1 and parts[0] in aliases and parts[1] in aliases:
        if len(parts) == 2 or (len(parts) == 3 and parts[2].isdigit()):
            return "_".join([aliases[parts[0]], aliases[parts[1]], *parts[2:]])
    return "q_" + digest(key)


def columns_for(form, schema, dictionary):
    cols = list(RESPONSE)
    sections = []
    for key in form["Keys"] or []:
        q = schema["Questions"][key]
        name = column_name(key, dictionary)
        label = q["Name"]
        rule = {"dependency": q["Dependency"], "value": q["Condition"]}
        if key.startswith("followup_"):
            parent_form = key.split("_")[1]
            parent = next((f for f in schema["Forms"] if f["ID"] == parent_form), {})
            rule.update(
                parent_form=parent_form,
                form_dependency=parent.get("Dependency"),
                form_value=parent.get("Condition"),
            )
        elif "_" in key:
            parent_key = key.rsplit("_", 1)[0]
            rule["parent"] = parent_key
            rule["parent_value"] = (
                schema["Questions"].get(parent_key, {}).get("Condition")
            )
        common = dict(question=key, condition=json.dumps(rule, ensure_ascii=False))
        if q["Type"] == "section":
            sections.append((key, label))
            continue
        if q["Type"] == "multipleChoice" and q["Options"]:
            for opt in q["Options"]:
                source = key + "_" + opt
                suffix = (
                    dictionary["option_names"]
                    .get(q["OptionSet"], {})
                    .get(opt, digest(opt))
                )
                var = name + "_" + suffix
                if len(var) > 56:
                    var = var[:42] + "_" + digest(source)
                detail = dict(**common, option=opt)
                cols.append(
                    Column(
                        var, source, label + " — " + opt, "indicator", YES_NO, **detail
                    )
                )
                if "{AMOUNT}" in opt:
                    cols.append(
                        Column(
                            var + "_count",
                            source,
                            label + " — " + opt,
                            "number",
                            measure="scale",
                            role="amount",
                            **detail,
                        )
                    )
            continue
        kind = {
            "number": "number",
            "painScale": "number",
            "date": "date",
            "singleChoice": "category",
        }.get(q["Type"], "string")
        codes = option_codes(q, dictionary) if kind == "category" else {}
        unit = {"age": "år", "height": "cm", "weight": "kg"}.get(name, "")
        if name == "dilator_length_cm":
            kind, unit, codes = "length", "cm", {}
        elif kind == "category" and not codes:
            kind = "string"
        measure = (
            "scale"
            if kind in {"number", "length"}
            else "ordinal"
            if q["OptionSet"] in ORDINAL
            else "nominal"
        )
        cols.append(Column(name, key, label, kind, codes, unit, measure, **common))
        for opt in codes:
            if "{AMOUNT}" in opt:
                cols.append(
                    Column(
                        name + "_amount_" + digest(opt),
                        key,
                        label + " — " + opt,
                        "number",
                        measure="scale",
                        option=opt,
                        role="amount",
                        **common,
                    )
                )
    return cols, sections


def amount_template(value):
    value = str(value).replace(
        "Jag har rökt tidigare, med slutat vid", "Jag har rökt tidigare, men slutat vid"
    )
    return re.sub(r"\{[^}]*\}", "{AMOUNT}", value)


def convert(c, raw, selected):
    if raw == "":
        return "" if c.kind == "string" else None
    if c.kind == "string":
        if len(raw.encode()) > 32767 or "\0" in raw:
            raise ValueError("text exceeds SAV field limits")
        return raw
    if c.kind == "indicator" or c.role == "amount":
        if selected is None and c.source != c.question:
            # Older CSVs store unselected counts and selected zeroes identically.
            if "{AMOUNT}" in c.option and float(raw) == 0:
                return None
            return int(float(raw) != 0) if c.kind == "indicator" else float(raw)
        if selected is None:  # single choice with a quantity
            selected = [raw]
        if not isinstance(selected, list):
            selected = [selected]
        match = next((str(v) for v in selected if amount_template(v) == c.option), None)
        if c.kind == "indicator":
            return int(match is not None)
        if match is None:
            return None
        amount = re.search(r"\{([^}]*)\}", match)
        if amount is None:
            raise ValueError("Missing quantity")
        number = float(amount[1].replace(",", "."))
        if not math.isfinite(number):
            raise ValueError("Invalid quantity")
        return number
    if c.kind == "category":
        return c.codes[amount_template(raw)]
    if c.kind in {"number", "length"}:
        value = float(
            raw.strip().removesuffix("cm").replace(",", ".")
            if c.kind == "length"
            else raw.replace(",", ".")
        )
        if not math.isfinite(value):
            raise ValueError("nonfinite")
        return value
    dt = datetime.fromisoformat(raw.replace("Z", "+00:00"))
    if c.kind == "date":
        dt = datetime.combine(dt.date(), datetime.min.time())
    elif dt.tzinfo:
        dt = dt.astimezone(timezone.utc).replace(tzinfo=None)
    return (dt - EPOCH).total_seconds()


def read_csv(archive, name):
    with archive.open(name) as stream:
        return list(
            csv.DictReader(io.TextIOWrapper(stream, encoding="utf-8-sig", newline=""))
        )


def put_csv(archive, name, headers, rows):
    stream = io.StringIO(newline="")
    out = csv.writer(stream)
    out.writerow(headers)
    out.writerows(rows)
    archive.writestr(name, stream.getvalue())


def short_label(value):
    # SAV variable labels have a byte limit. Keep the complete label in the codebook.
    return " ".join(value.split()).encode()[:252].decode(errors="ignore")


def append_analysis(path, schema, dictionary):
    manifest, book, values, quality, exceptions = [], [], [], [], []
    with (
        zipfile.ZipFile(path, "a", compression=zipfile.ZIP_DEFLATED) as archive,
        tempfile.TemporaryDirectory(dir=Path(path).parent) as tmp,
    ):
        participants = read_csv(archive, "participants.csv")
        registry = dict(ID="participants", Name="Participants", CSV="participants.csv")
        for form in [registry, *(schema["Forms"] or [])]:
            fid = form["ID"]
            is_registry = form is registry
            dataset = (
                "participants"
                if is_registry
                else dictionary["forms"].get(fid, "form_" + digest(fid))
            )
            rows = (
                participants
                if is_registry
                else read_csv(archive, form["CSV"])
                if form["CSV"]
                else []
            )
            sav = "spss/" + dataset + ".sav" if is_registry or rows else ""
            manifest.append(
                (
                    fid,
                    form["Name"] or fid,
                    form["CSV"],
                    sav,
                    len(rows),
                    dictionary["version"],
                    schema["Exported"],
                )
            )
            if not sav:
                continue
            cols, sections = (
                (PARTICIPANTS, [])
                if is_registry
                else columns_for(form, schema, dictionary)
            )
            for key, label in sections:
                book.append((dataset, "", key, key, label, "section", "", "", "", ""))
            stats = Counter()
            if not is_registry:
                dates = Counter(
                    (r["user"], r["date"]) for r in rows if r["user"] and r["date"]
                )
                stats["repeated_participant_date_groups"] = sum(
                    n > 1 for n in dates.values()
                )
                stats["unknown_question_keys"] = sum(
                    not schema["Questions"][k]["Type"] for k in (form["Keys"] or [])
                )
            frame, formats, labels, measures, value_labels = {}, {}, {}, {}, {}
            selections = form.get("Checkboxes", {})
            for response, answers in selections.items():
                for key, selected in answers.items():
                    options = schema["Questions"][key]["Options"]
                    for item in selected if isinstance(selected, list) else [selected]:
                        if amount_template(item) not in options:
                            stats["unknown_checkbox_selections"] += 1
                            exceptions.append(
                                (
                                    dataset,
                                    response,
                                    key,
                                    "unknown_checkbox_selection",
                                    item,
                                )
                            )
            for c in cols:
                if c.name in frame:
                    raise ValueError("Duplicate analysis name: " + c.name)
                book.append(
                    (
                        dataset,
                        c.name,
                        c.source,
                        c.question,
                        c.label,
                        c.kind,
                        "scale" if c.kind in {"date", "datetime"} else c.measure,
                        c.unit,
                        c.option,
                        c.condition,
                    )
                )
                measures[c.name] = c.measure
                labels[c.name] = short_label(c.label)
                if c.codes:
                    formats[c.name] = "F16.0" if c.kind == "category" else "F1.0"
                    value_labels[c.name] = {
                        code: short_label(label) for label, code in c.codes.items()
                    }
                    values.extend(
                        (dataset, c.name, code, label)
                        for label, code in c.codes.items()
                    )
                if c.kind in {"date", "datetime"}:
                    measures[c.name] = "scale"
                    formats[c.name] = "DATE11" if c.kind == "date" else "DATETIME23.3"
                data = []
                for row in rows:
                    raw = row[c.source]
                    originals = form.get("Originals", {}).get(row["id"], {})
                    if c.question in originals:
                        original = originals[c.question]
                        raw = "" if original is None else json.dumps(original, ensure_ascii=False)
                    try:
                        data.append(
                            convert(
                                c, raw, selections.get(row["id"], {}).get(c.question)
                            )
                        )
                    except (ValueError, KeyError, OverflowError):
                        exceptions.append(
                            (dataset, row["id"], c.name, "conversion_failed", raw)
                        )
                        stats["conversion_failed." + c.name] += 1
                        data.append("" if c.kind == "string" else None)
                frame[c.name] = pd.Series(
                    data, dtype=object if c.kind == "string" else "float64"
                )
            output = Path(tmp) / (dataset + ".sav")
            pyreadstat.write_sav(
                pd.DataFrame(frame),
                str(output),
                column_labels=labels,
                variable_value_labels=value_labels,
                variable_measure=measures,
                variable_format=formats,
            )
            archive.write(output, sav)
            quality.extend(
                (dataset, metric, count) for metric, count in sorted(stats.items())
            )
        put_csv(
            archive,
            "manifest.csv",
            [
                "form_id",
                "form",
                "source_csv",
                "sav_file",
                "rows",
                "schema_version",
                "exported_utc",
            ],
            manifest,
        )
        put_csv(
            archive,
            "codebook.csv",
            [
                "dataset",
                "variable",
                "source_column",
                "question_key",
                "full_label",
                "type",
                "measure",
                "unit",
                "option",
                "branch_rule",
            ],
            book,
        )
        put_csv(
            archive,
            "value_labels.csv",
            ["dataset", "variable", "code", "label"],
            values,
        )
        put_csv(archive, "quality_report.csv", ["dataset", "metric", "count"], quality)
        put_csv(
            archive,
            "conversion_exceptions.csv",
            ["dataset", "record_id", "variable_or_key", "reason", "original_value"],
            exceptions,
        )
        archive.writestr(
            "README.txt",
            """Open the files in spss/ directly in SPSS. Join questionnaire participant_id to
participants.participant_id. Registry fields describe the participant at export time.
Each questionnaire row is one submission linked to a current participant.
The questionnaire CSV code and SAV study_code come from that participant. Keep response_id when studying repeat days.
report_date is the recorded calendar day. Submission, start and update times are UTC.
A missing numeric answer is system-missing. Blank text indicates no recorded text.
Historical blanks can mean skipped or hidden. An answered checkbox question uses
1 for selected and 0 for unselected. A quantity is present only for a selected option.
See manifest.csv for all forms (including zero submissions), codebook.csv for full
wording and current branching metadata, and value_labels.csv for categorical codes.
The original CSV files accompany the SAV files. Check quality_report.csv and
conversion_exceptions.csv for repeated days and unmapped responses.
""",
        )


if __name__ == "__main__":
    payload = json.load(sys.stdin)
    append_analysis(sys.argv[1], payload["Schema"], payload["Dictionary"])
