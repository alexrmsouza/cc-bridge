param(
    [Parameter(Mandatory)] [ValidateRange(1, 2147483647)] [int] $ProcessId,
    [ValidateRange(1, 3600)] [int] $DurationSeconds = 30
)

$ErrorActionPreference = 'Stop'

if (-not ('BridgeMeasurement.Native' -as [type])) {
    Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
namespace BridgeMeasurement {
    [StructLayout(LayoutKind.Sequential)]
    public struct IoCounters {
        public ulong ReadOperationCount, WriteOperationCount, OtherOperationCount;
        public ulong ReadTransferCount, WriteTransferCount, OtherTransferCount;
    }
    public static class Native {
        [DllImport("kernel32.dll", SetLastError=true)]
        public static extern bool GetProcessIoCounters(IntPtr process, out IoCounters counters);
    }
}
'@
}

function Get-IoCounters($Process) {
    $counters = New-Object BridgeMeasurement.IoCounters
    if (-not [BridgeMeasurement.Native]::GetProcessIoCounters($Process.Handle, [ref]$counters)) {
        throw [ComponentModel.Win32Exception]::new([Runtime.InteropServices.Marshal]::GetLastWin32Error())
    }
    $counters
}

$process = Get-Process -Id $ProcessId
$logicalCores = [Environment]::ProcessorCount
$executableBytes = (Get-Item -LiteralPath $process.Path).Length
$startIo = Get-IoCounters $process
$startCpu = $process.TotalProcessorTime.TotalSeconds
$peakPrivateBytes = $process.PrivateMemorySize64
$peakWorkingSetBytes = $process.PeakWorkingSet64
$gpuAvailable = $true
$gpuSampleCount = 0
$gpuPeakPercent = 0.0
$gpuSumPercent = 0.0
$watch = [Diagnostics.Stopwatch]::StartNew()

while ($watch.Elapsed.TotalSeconds -lt $DurationSeconds) {
    Start-Sleep -Milliseconds 200
    $process.Refresh()
    if ($process.HasExited) { throw "Process $ProcessId exited during measurement." }
    $peakPrivateBytes = [Math]::Max($peakPrivateBytes, $process.PrivateMemorySize64)
    $peakWorkingSetBytes = [Math]::Max($peakWorkingSetBytes, $process.PeakWorkingSet64)

    if ($gpuAvailable) {
        try {
            $engines = @(Get-CimInstance Win32_PerfFormattedData_GPUPerformanceCounters_GPUEngine -ErrorAction Stop |
                Where-Object Name -Match "^pid_${ProcessId}_")
            $gpuPercent = 0.0
            foreach ($engine in $engines) { $gpuPercent += [double]$engine.UtilizationPercentage }
            $gpuPeakPercent = [Math]::Max($gpuPeakPercent, $gpuPercent)
            $gpuSumPercent += $gpuPercent
            $gpuSampleCount++
        } catch {
            $gpuAvailable = $false
        }
    }
}

$process.Refresh()
$endIo = Get-IoCounters $process
$cpuSeconds = $process.TotalProcessorTime.TotalSeconds - $startCpu
$elapsedSeconds = $watch.Elapsed.TotalSeconds
$corePercent = 100.0 * $cpuSeconds / $elapsedSeconds
$gpu = if ($gpuSampleCount -gt 0) {
    @{ available = $true; samples = $gpuSampleCount; peak_engine_sum_percent = $gpuPeakPercent; mean_engine_sum_percent = $gpuSumPercent / $gpuSampleCount }
} else { @{ available = $false; samples = 0 } }

[ordered]@{
    process_id = $ProcessId
    elapsed_seconds = $elapsedSeconds
    logical_processors = $logicalCores
    cpu_seconds = $cpuSeconds
    cpu_core_equivalent_percent = $corePercent
    cpu_machine_normalized_percent = $corePercent / $logicalCores
    lifetime_peak_working_set_bytes = $peakWorkingSetBytes
    sampled_peak_private_bytes = $peakPrivateBytes
    executable_bytes = $executableBytes
    logical_process_io = @{
        read_operations = $endIo.ReadOperationCount - $startIo.ReadOperationCount
        write_operations = $endIo.WriteOperationCount - $startIo.WriteOperationCount
        other_operations = $endIo.OtherOperationCount - $startIo.OtherOperationCount
        read_bytes = $endIo.ReadTransferCount - $startIo.ReadTransferCount
        write_bytes = $endIo.WriteTransferCount - $startIo.WriteTransferCount
        other_bytes = $endIo.OtherTransferCount - $startIo.OtherTransferCount
    }
    gpu = $gpu
} | ConvertTo-Json -Depth 3
