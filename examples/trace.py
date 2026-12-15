"""Compare exactly the same selections against two real or simulated indexes."""
import argparse
from bucketport import samples, analyze

def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("manifest")
    parser.add_argument("indexes", nargs="+")
    parser.add_argument("--count", type=int, default=128)
    args = parser.parse_args()
    from itertools import islice
    paths = [p for row in islice(samples(".",manifest=args.manifest), args.count)
             for p in row["paths"]]
    for index in args.indexes:
        print(index, analyze(".", paths, index=index))

if __name__ == "__main__":
    main()
