BEGIN {
    FS = "\t"
    violations = 0
    stale = 0
    exempted = 0
    while ((read_rc = (getline body_line < body_file)) > 0) {
        sub(/\r$/, "", body_line)
        body_count[relative_file SUBSEP body_line]++
    }
    if (read_rc < 0) {
        print "READ_ERROR: cannot read body file " body_file > "/dev/stderr"
        exit 2
    }
    if (close(body_file) < 0) {
        print "READ_ERROR: cannot close body file " body_file > "/dev/stderr"
        exit 2
    }
}
NR == FNR {
    relative = $1
    families = $2
    budget = $3 + 0
    hash = $4
    text = $5
    for (i = 6; i <= NF; i++) {
        text = text FS $i
    }
    sub(/\r$/, "", text)
    key = relative SUBSEP text
    family_set[key] = families
    budgets[key] = budget
    hashes[key] = hash
    original[key] = text
    next
}
{
    family = $1
    line_number = $2
    text = $3
    for (i = 4; i <= NF; i++) {
        text = text FS $i
    }
    sub(/\r$/, "", text)
    key = relative_file SUBSEP text
    if (key in budgets) {
        allowed_families = "," family_set[key] ","
        wanted_family = "," family ","
        if (allowed_families ~ wanted_family) {
            matched[key]++
            if (!(key in disclosed)) {
                disclosed[key] = 1
                exempted++
            }
            next
        }
    }
    print family ":" line_number ":" text
    violations++
}
END {
    for (key in budgets) {
        if (index(key, relative_file SUBSEP) == 1 && (body_count[key] != budgets[key] || matched[key] == 0)) {
            print "STALE_OR_BUDGET_EXCEEDED_EXEMPTION: " original[key] > "/dev/stderr"
            stale++
        }
    }
    printf "EXEMPTED_LINES=%d\n", exempted > summary_file
    if (stale > 0) {
        exit 2
    }
    if (violations > 0) {
        exit 1
    }
}
