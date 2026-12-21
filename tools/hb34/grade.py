'''Executed in the offline verifier, with no grading data mounted in the solver.'''
from pathlib import Path
import re
import subprocess as sp
import sys
import tempfile


def rtl(text, tests):
    clean = re.sub(r'//[^\n]*|/\*.*?\*/', ' ', text, flags=re.S)
    if re.search(r'\b(?:RefModule|tb|top_module1|stim1|stats1)\b|`include|\$(?!clog2\b|signed\b|unsigned\b|bits\b)', clean):
        return False
    with tempfile.TemporaryDirectory() as work:
        Path(work, 'answer.sv').write_text(text)
        try:
            sp.run(['iverilog', '-g2012', '-s', 'tb', '-o', 'sim', tests/'test.sv', tests/'ref.sv', 'answer.sv'],
                   cwd=work, check=True, timeout=15, stdout=sp.DEVNULL, stderr=sp.DEVNULL)
            res = sp.run(['vvp', 'sim'], cwd=work, check=True, stdout=sp.PIPE, stderr=sp.DEVNULL, timeout=20)
        except (sp.CalledProcessError, sp.TimeoutExpired):
            return False
        matches = re.findall(rb'^Mismatches: (\d+) in (\d+) samples\s*$', res.stdout, re.M)
        return len(matches) == 1 and int(matches[0][0]) == 0 and int(matches[0][1]) > 0


def grade(work, tests):
    analog = (tests/'fixture').exists()
    answer = work/('answer.cir' if analog else 'answer.sv')
    if not answer.is_file() or answer.stat().st_size > 262144:
        return False
    text = answer.read_text(errors='replace')
    if not analog:
        return rtl(text, tests)
    from circuitrubric import load_task, grade as score, Credit
    task, = (t for t in load_task(tests/'fixture') if t.prompt_id == 'verbose')
    return score(text, task).credit == Credit.FULL


if __name__ == '__main__':
    value = grade(Path(sys.argv[1]), Path(__file__).resolve().parent)
    Path(sys.argv[2]).write_text(str(int(value))+'\n')
