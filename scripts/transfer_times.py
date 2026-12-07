import argparse
import json
import pathlib

TRANSFER_TIME_HEADER = "FileName,FileSize(bytes),TransferTime(ms),FileOp"

def log_to_csv(d: dict[str, object]) -> str:
    """Take in a single log entry line and convert it to a single CSV line."""
    # CSV Line will have the following fields
    # FileName,FileSize,TransferTime,FileOp
    return ",".join(map(str, (d["file-path"], d["file-size"], d["transaction-duration-ms"], d["file-operation"]))) + "\n"

def main() -> None:
    parser = argparse.ArgumentParser(
        prog="Parse FTP server logs to get transfer times in CSV format.",
    )
    parser.add_argument(
        "-f", "--file",
        type=pathlib.Path,
        required=True,
        help="The log file to parse.",
    )
    parser.add_argument(
        "-o", "--output",
        type=pathlib.Path,
        default=pathlib.Path("transfer_times.csv"),
        help="The output file path to write to.",
    )
    args = parser.parse_args()
    in_file: pathlib.Path = args.file
    out_file: pathlib.Path = args.output
    with (
        in_file.open("r", encoding="utf-8") as log_file,
        out_file.open("w", encoding="utf-8") as csv_file,
        ):
        csv_file.write(TRANSFER_TIME_HEADER+"\n")
        csv_file.writelines(
            map(
                log_to_csv,
                sorted(
                    filter(
                        lambda d: "file-path" in d and d["file-size"] > 0,
                        map(
                            json.loads,
                            log_file.readlines(),
                        )
                    ),
                    key=lambda d: d["file-size"]
                )
            ),
        )

if __name__ == "__main__":
    main()