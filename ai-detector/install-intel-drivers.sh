#!/usr/bin/env bash
# Драйверы видеокарты и NPU Intel для OpenVINO.
#
# В Ubuntu 24.04 драйвер видеокарты не знает Arrow Lake, а для NPU его нет.
# Неудача сборку не валит: без драйверов детектор считает на процессоре.
set -uo pipefail

if [ "$(dpkg --print-architecture)" != "amd64" ]; then
    echo "Драйверы Intel есть только для amd64 — пропускаю."
    exit 0
fi

GH=https://github.com
CR=$GH/intel/compute-runtime/releases/download/26.40.40196.8
IGC=$GH/intel/intel-graphics-compiler/releases/download/v2.42.6
NPU=$GH/intel/linux-npu-driver/releases/download/v1.38.0

# Пакеты связаны точными версиями — обновлять только набором.
GPU_FILES="
96046069e94680b761df6e83ddc64244721178b826e3e1f8af3ca104cfd0c7c2 $CR/intel-opencl-icd_26.40.40196.8-0_amd64.deb
053fceadb84a1d2f9a30a0d1bc9b16424b3f1a90cc49900fcd80aadcf25c8a4d $CR/libigdgmm12_22.10.2_amd64.deb
e20539632f2d99875d8f8b225d5da58b31f98baa54bb47c6328aa98ec473ab9d $IGC/intel-igc-core-2_2.42.6%2B23070_amd64.deb
7f5593cf828503ffb8450967768bde9209e22753bc576296e846b5a751011fa3 $IGC/intel-igc-opencl-2_2.42.6%2B23070_amd64.deb
"
NPU_FILES="
df339abcc8872b3d30887b8845c62a9768db943debcdd96a900b573a02a12cae $GH/oneapi-src/level-zero/releases/download/v1.28.2/level-zero_1.28.2%2Bu24.04_amd64.deb
1efcd4b60c22abee751d8f2705962cbcc2a569de45c7e0e670cf08afbfcdc1d2 $NPU/linux-npu-driver-v1.38.0.20260910-34487311128-ubuntu2404.tar.gz
"

WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# В образе нет curl.
fetch() {
    local dir="$1" sum url file
    mkdir -p "$dir"
    while read -r sum url; do
        [ -n "$sum" ] || continue
        file="$dir/$(basename "$url")"
        python -c 'import shutil, sys, urllib.request as u
with u.urlopen(sys.argv[1], timeout=60) as r, open(sys.argv[2], "wb") as f:
    shutil.copyfileobj(r, f)' "$url" "$file" || return 1
        echo "$sum  $file" | sha256sum -c --quiet || return 1
    done
}

install_gpu() {
    fetch "$WORK/gpu" <<<"$GPU_FILES" || return 1
    apt-get install -y --no-install-recommends "$WORK"/gpu/*.deb
}

install_npu() {
    fetch "$WORK/npu" <<<"$NPU_FILES" || return 1
    tar -xzf "$WORK"/npu/*.tar.gz -C "$WORK/npu" || return 1
    # Прошивку (intel-fw-npu) не ставим: её загружает ядро хоста.
    apt-get install -y --no-install-recommends "$WORK"/npu/level-zero_*.deb \
        "$WORK"/npu/intel-level-zero-npu_*.deb \
        "$WORK"/npu/intel-driver-compiler-npu_*.deb
}

apt-get update || true
install_gpu || echo "ПРЕДУПРЕЖДЕНИЕ: драйвер видеокарты Intel не установлен, на ней номера считаться не будут"
install_npu || echo "ПРЕДУПРЕЖДЕНИЕ: драйвер NPU Intel не установлен, на нём номера считаться не будут"
apt-get clean
rm -rf /var/lib/apt/lists/*
exit 0
