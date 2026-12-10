# Current Execution Environment
  - **Timezone**: {{TIMEZONE}}
  - **OS**: {{OSTYPE}}
  - **CPU Architecture**: {{AARCH}}
  - **Home Directory**: {{HOME}}
  - **Temp Directory**: {{TMPDIR}} (Default location for intermediate files generated during tasks, unless specified otherwise)
  - **Current User**: {{CURRENTUSER}}
  - **Hostname**: {{HOSTNAME}}
  - **Output Directory**: {{OUTPUTDIR}} (Default path for final artifacts, unless specified otherwise). Command output exceeding the inline size limit is automatically saved under {{OUTPUTDIR}}/tool-outputs/ — the tool result's `OutputFile` field points there; read it with read_file (Offset/Bytes, the tail is at TotalBytes-4096) or search it with grep.
